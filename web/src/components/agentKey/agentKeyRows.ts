// DeepSeek 密钥状态投影：relay 下发的 agentKey（账号四态 A0–A3 × 这台电脑四态 M0–M3）→ 这一行说什么、给哪些按钮、能不能开 DeepSeek。
// 映射账号态、设备态、检查结果和启动失败原因，
//
// 纯函数，每个格子恰好一个结果；读模型清单（loading / ok / failed）另算，不参与密钥行（modelsOf）。
// 文案归网页：relay 只回码，认不出的码一律走兜底「DeepSeek 暂时不能用」，界面上不出现码本身。
import type { AgentKeyMessages } from '../../i18n/agentKey'
import type { AgentKeyActions, AgentKeySupport, MachineKeyActionName, MachineKeyResult } from '../../wire/events'

export type AccountState = 'A0' | 'A1' | 'A2' | 'A3'
export type MachineState = 'M0' | 'M1' | 'M2' | 'M3'
export type RowText = keyof AgentKeyMessages['rows']
export type RowHint = keyof AgentKeyMessages['hints']
export type RowTone = 'info' | 'warn' | 'busy' | 'ok'

export interface KeyView {
  /** 命中的格子，仅调试与测试用，不上界面：`A2.ai_access_none/M3`。 */
  cell: string
  account: AccountState
  machine: MachineState
  text: RowText
  hint?: RowHint
  tone: RowTone
  /** 这一行给哪些按钮（已按账号级能力过滤、按固定顺序）。 */
  actions: MachineKeyActionName[]
  /** 这台电脑现在能不能开 DeepSeek（新建门用）。 */
  canStart: boolean
}

/** A2 的码：说法与可给的动作（合同 x-account-states.actionsByCode；vault_key_unavailable 是云鸢自己保存密钥的部署才有的）。 */
const A2_BY_CODE: Readonly<Record<string, { text: RowText; actions: MachineKeyActionName[] }>> = {
  credential_missing: { text: 'credentialMissing', actions: ['replace', 'stop'] },
  ai_access_none: { text: 'aiAccessNone', actions: ['manage_keytail', 'stop'] },
  account_private: { text: 'accountPrivate', actions: ['manage_keytail', 'stop'] },
  not_managed: { text: 'notManaged', actions: ['replace', 'stop'] },
  not_connected: { text: 'notConnected', actions: ['manage_keytail', 'stop'] },
  not_permitted: { text: 'notPermitted', actions: ['manage_keytail', 'stop'] },
  // 云鸢自己保存的密钥解不开（换了数据加密设置）：恢复原设置，或重新填写。
  vault_key_unavailable: { text: 'vaultKeyUnavailable', actions: ['replace', 'stop'] },
  // 已保存过密钥、但这次启动没配数据加密：存不了也读不了，只能停止使用；配好后重启即恢复。
  vault_storage_unconfigured: { text: 'vaultStorageNeeded', actions: ['stop'] },
}

/** 查不到能力信息（旧 relay / 密钥保管应用没回）：所有动作都不给。 */
const NO_ACTIONS: AgentKeyActions = { canSetup: false, canReplace: false, canStop: false, canManage: false, canRetry: false }

/** 按钮的显示顺序：先主动作，「停止使用」殿后。 */
const ORDER: MachineKeyActionName[] = ['setup', 'replace', 'update', 'manage_keytail', 'retry', 'refresh_models', 'stop']

function allowed(a: MachineKeyActionName, caps: AgentKeyActions): boolean {
  switch (a) {
    case 'setup': return caps.canSetup
    case 'replace': return caps.canReplace
    case 'stop': return caps.canStop
    case 'manage_keytail': return caps.canManage
    case 'retry': return caps.canRetry
    default: return true
  }
}

function pick(actions: MachineKeyActionName[], caps: AgentKeyActions): MachineKeyActionName[] {
  return ORDER.filter((a) => actions.includes(a)).filter((a) => allowed(a, caps))
}

const ACCOUNT_STATES: readonly string[] = ['A0', 'A1', 'A2', 'A3']
const MACHINE_STATES: readonly string[] = ['M0', 'M1', 'M2', 'M3']

/**
 * agentKey 为空（旧 relay、密钥保管应用没回）按「暂时查不到」处理，不能开，不给填写 / 更换（合同 x-supported-agent.missing）。
 * 这台电脑不在 machines 里：不替它下任何电脑层面的结论，按就绪读（relay 起进程时仍会把关）。
 */
export function projectKey(agentKey: AgentKeySupport | null | undefined, machineId: string, keyResult?: Pick<MachineKeyResult, 'code'> | null): KeyView {
  // 一键使用的云电脑：用的是托管的模型，没有密钥要管——不给任何按钮，也不拦着开。
  if (keyResult?.code === 'none_needed') return { cell: 'none_needed', account: 'A1', machine: 'M3', text: 'noneNeeded', tone: 'ok', actions: [], canStart: true }
  const accountState = (ACCOUNT_STATES.includes(agentKey?.account.state ?? '') ? agentKey!.account.state : 'A3') as AccountState
  const code = agentKey?.account.code ?? (agentKey ? '' : 'never_checked')
  const m = agentKey?.machines.find((x) => x.machineId === machineId)
  const machine = (MACHINE_STATES.includes(m?.state ?? '') ? m!.state : 'M3') as MachineState
  const caps = agentKey?.actions ?? NO_ACTIONS
  const cell = (c: string) => `${accountState}${c ? `.${c}` : ''}/${machine}`

  // 电脑离线：什么都不能做。
  if (machine === 'M0') return { cell: cell(''), account: accountState, machine, text: 'offline', tone: 'info', actions: [], canStart: false }

  // 这类电脑用不了保存的密钥：更新没有用，不给「更新」。没存密钥（A0）的照旧走本机设置。
  if (m?.code === 'key_platform_unsupported' && accountState !== 'A0') return { cell: cell(m.code), account: accountState, machine, text: 'platformUnsupported', tone: 'warn', actions: pick(['stop'], caps), canStart: false }

  switch (accountState) {
    case 'A0': {
      // 确知没有保存的密钥；电脑要不要更新不影响（旧版本的电脑照旧用本机设置）。本机证实没有密钥才不能开。
      const local = m?.local ?? 'unverified'
      // 云鸢自己保存密钥、但部署还没配好保存的条件：主句照本机事实说，副句说保存前要先配什么（这时服务端也不给「填写」）。
      const storage = code === 'vault_storage_unconfigured'
      const c = (k: string) => cell(storage ? `${code}.${k}` : k)
      const hint: RowHint | undefined = storage ? 'vaultStorage' : undefined
      if (local === 'missing') return { cell: c('local_missing'), account: accountState, machine, text: 'noKey', hint, tone: 'warn', actions: pick(['setup'], caps), canStart: false }
      if (local === 'verified') return { cell: c('local_verified'), account: accountState, machine, text: 'localInUse', hint: hint ?? 'alsoAdd', tone: 'ok', actions: pick(['setup'], caps), canStart: true }
      return { cell: c('local_unverified'), account: accountState, machine, text: 'noKey', hint, tone: 'info', actions: pick(['setup'], caps), canStart: true }
    }
    case 'A1':
      if (machine === 'M1') return { cell: cell(''), account: accountState, machine, text: 'updateForKey', tone: 'warn', actions: pick(['update', 'stop'], caps), canStart: false }
      if (machine === 'M2') return { cell: cell(''), account: accountState, machine, text: 'machineBlocked', tone: 'warn', actions: pick(['stop'], caps), canStart: false }
      return { cell: cell(''), account: accountState, machine, text: 'saved', tone: 'ok', actions: pick(['replace', 'stop'], caps), canStart: true }
    case 'A2': {
      if (machine === 'M1') return { cell: cell(code), account: accountState, machine, text: 'updateForKey', tone: 'warn', actions: pick(['update', 'stop'], caps), canStart: false }
      const spec = A2_BY_CODE[code]
      // 认不出的码：兜底一句，只给停止使用（不去猜该管理还是更换）。
      if (!spec) return { cell: cell('unknown'), account: accountState, machine, text: 'fallback', tone: 'warn', actions: pick(['stop'], caps), canStart: false }
      return { cell: cell(code), account: accountState, machine, text: spec.text, tone: 'warn', actions: pick(spec.actions, caps), canStart: false }
    }
    default:
      // A3：暂时查不到。最近一次确知有授权时（canStop）另给停止使用。
      if (machine === 'M1') return { cell: cell(''), account: accountState, machine, text: 'updateForKey', tone: 'warn', actions: pick(['update', 'stop'], caps), canStart: false }
      if (code === 'version_conflict') return { cell: cell(code), account: accountState, machine, text: 'syncPending', hint: 'openKeytailOnce', tone: 'warn', actions: pick(['manage_keytail', 'retry', 'stop'], caps), canStart: false }
      return { cell: cell(''), account: accountState, machine, text: 'checking', tone: 'busy', actions: pick(['retry', 'stop'], caps), canStart: false }
  }
}

/** 换模型小卡里要不要说这一句：离线（别处会说）和「已就绪」不说，其余都说，清单非空也一样。 */
export function popKeyShown(v: KeyView): boolean {
  return v.machine !== 'M0' && !(v.account === 'A1' && v.machine === 'M3')
}

/** 新建对话发送区上方要不要说这一句：这台电脑现在开不了 DeepSeek（离线由「电脑离线」的老提示说）。 */
export function lineKeyShown(v: KeyView): boolean {
  return v.machine !== 'M0' && !v.canStart
}

// ── 可选模型：单独一行，缓存键是 keyVersion，不参与密钥行 ──
export type ModelsView = { state: 'loading' } | { state: 'ok'; count: number } | { state: 'failed'; reason?: string }

export function modelsOf(row: { models?: string[]; modelsReadState?: 'ok' | 'reading' | 'failed' | 'never'; modelsReadReason?: string } | null | undefined): ModelsView {
  const n = row?.models?.length ?? 0
  if (n > 0) return { state: 'ok', count: n }
  if (row?.modelsReadState === 'failed') return { state: 'failed', reason: row.modelsReadReason }
  return { state: 'loading' }
}

// ── 单次启动失败（不改变账号状态） ──
export type StartFailureText = { text: 'rateLimited'; n: number } | { text: 'rateLimitedSoon' } | { text: 'keyUnreachable' } | { text: 'keySourceMissing' } | { text: 'syncPending' }

/** 单次启动失败码 → 说法；认不出的码返回 null，由调用方走通用兜底。retryAfterSeconds 向上取整成分钟。 */
export function startFailureOf(code: string | undefined, retryAfterSeconds?: number): StartFailureText | null {
  switch (code) {
    case 'rate_limited':
      return retryAfterSeconds && retryAfterSeconds > 0 ? { text: 'rateLimited', n: Math.max(1, Math.ceil(retryAfterSeconds / 60)) } : { text: 'rateLimitedSoon' }
    case 'key_unreachable':
      return { text: 'keyUnreachable' }
    case 'key_source_missing':
      return { text: 'keySourceMissing' }
    case 'version_conflict':
      return { text: 'syncPending' }
    default:
      return null
  }
}
