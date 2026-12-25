// 电脑自更新状态的唯一来源：机群视图与设备页都读这里，升级中 / 失败 / 已回滚 / 坏版本已拦各说同一句话。
// relay 只回码不回文案：「已回滚」那两句是给用户的操作指引（尤其「把安装目录加进信任列表」），
// 服务端不知道账号语言，必须在这里按码查。
import { t, tn, type MessageKey } from '../i18n'
import { formatDateTime } from './datetime'
import type { Machine } from '../wire/view'

export type MachineUpgradeKind = 'upgrading' | 'failed' | 'rolled-back' | 'blocked'
export interface MachineUpgradeBadge { kind: MachineUpgradeKind; label: string; cls: string }

// 「有更新」这一侧的状态（relay 按机器现算的 updateState）：设备页列表行、机群树、详情面板读同一份。
// 白名单：认不出的状态码退回通用的「有更新」，认不出的不可用原因退回「需要手动更新」，码本身不进界面。
export type MachineUpdateKind = 'available' | 'busy' | 'idle' | 'scheduled' | 'installing' | 'manual' | 'paused' | 'bad-version' | 'partial' | 'held'
export interface MachineUpdateBadge {
  kind: MachineUpdateKind
  /** 设备页列表行里的整句徽标。 */
  label: string
  /** 机群树里版本号后面那一枚（地方窄，更短）。 */
  short: string
  cls: string
  /** 点开更新对话框的默认模式；null = 这个状态点不开（没有可做的事）。 */
  open: 'now' | 'when_idle' | 'cancel' | null
}

// 仅这四种显徽标（ok / 空不显，避免噪声）。
const BADGES: Record<MachineUpgradeKind, { key: MessageKey; cls: string }> = {
  upgrading: { key: 'tree.upgradeUpgrading', cls: 'up-upgrading' },
  failed: { key: 'tree.upgradeFailed', cls: 'up-failed' },
  'rolled-back': { key: 'tree.upgradeRolledBack', cls: 'up-rolledback' },
  blocked: { key: 'tree.upgradeBlocked', cls: 'up-blocked' },
}

const DAY_MS = 24 * 3600_000

/** 版本低于最低兼容版本时 relay 给的原因（机器离线后也保留）；没有就是 null。 */
function belowMin(m: Pick<Machine, 'updateWaitingFor'>): { cause: string; target: string } | null {
  const r = m.updateWaitingFor?.[0]
  return r?.code === 'below_min_version' ? { cause: r.cause ?? '', target: r.target ?? '' } : null
}

export function machineUpdateBadge(m: Pick<Machine, 'updateWaitingFor' | 'updateState' | 'updateUnavailable' | 'updateLastRun' | 'upgradePendingTarget' | 'updateHeld' | 'owned' | 'online' | 'upgradeBlockersKnown'>, now = Date.now()): MachineUpdateBadge | null {
  const mk = (kind: MachineUpdateKind, key: MessageKey, shortKey: MessageKey, cls: string, open: MachineUpdateBadge['open'], n?: number): MachineUpdateBadge =>
    ({ kind, label: t(key, { n: n ?? 0 }), short: t(shortKey, { n: n ?? 0 }), cls, open })
  // 版本太旧：自动更新中显示「正在更新」，没法自动更新或没成功显示「需要手动更新」；都没有可点的操作。
  const low = belowMin(m)
  if (low) {
    return low.cause === 'cannot_self_update' || low.cause === 'update_failed'
      ? mk('manual', 'dev.update.badge.manual', 'dev.update.badge.manual', 'up-update-manual', null)
      : mk('installing', 'dev.update.badge.installing', 'dev.update.badge.installing', 'up-update-installing', null)
  }
  const state = m.updateState
  const mine = m.owned !== false
  if (!state) {
    const run = m.updateLastRun
    if (run && run.notReopened > 0 && now - Date.parse(run.finishedAt) < DAY_MS) {
      return mk('partial', 'dev.update.badge.resultPartial', 'dev.update.badge.resultPartial', 'up-update-partial', null, run.notReopened)
    }
    return null
  }
  if (state === 'installing') return mk('installing', 'dev.update.badge.installing', 'dev.update.badge.installing', 'up-update-installing', null)
  // 离线、或不归你更新：能做的事只有等，徽标不引人去点。
  const act = mine && m.online
  // 自动更新暂停时保留同一套安装条件。
  if (m.updateHeld && m.upgradePendingTarget && (state === 'ready' || state === 'busy' || state === 'idle' || (state === 'unavailable' && m.updateUnavailable === 'activity_unknown'))) {
    const open = !act || state === 'unavailable' ? null : state === 'busy' ? 'when_idle' : 'now'
    return mk('held', 'dev.update.badge.held', 'dev.update.badge.held', 'up-update-busy', open)
  }
  switch (state) {
    case 'window':
      return mk('available', 'dev.update.badge.available', 'dev.update.badge.availableShort', 'up-update-busy', act ? 'now' : null)
    case 'ready':
      return null
    case 'busy':
      return mk('busy', 'dev.update.badge.busy', 'dev.update.badge.availableShort', 'up-update-busy', act ? 'when_idle' : null)
    case 'idle':
      return mk('idle', 'dev.update.badge.idle', 'dev.update.badge.idleShort', 'up-update-idle', act ? 'now' : null)
    case 'scheduled':
      return mk('scheduled', 'dev.update.badge.scheduled', 'dev.update.badge.scheduled', 'up-update-scheduled', act ? 'cancel' : null)
    case 'unavailable':
      switch (m.updateUnavailable) {
        case 'paused':
          return mk('paused', 'dev.update.badge.paused', 'dev.update.badge.paused', 'up-update-paused', null)
        case 'bad_version':
          return mk('bad-version', 'dev.update.badge.badVersion', 'dev.update.badge.badVersion', 'up-update-bad', act && m.upgradeBlockersKnown ? 'now' : null)
        case 'activity_unknown':
          return mk('available', 'dev.update.badge.available', 'dev.update.badge.availableShort', 'up-update-busy', null)
        case 'offline':
          return null
        default:
          return mk('manual', 'dev.update.badge.manual', 'dev.update.badge.manual', 'up-update-manual', null)
      }
  }
  // 没见过的状态码：有待装的更新就说「有更新」，否则什么都不说。
  return m.upgradePendingTarget ? mk('available', 'dev.update.badge.available', 'dev.update.badge.availableShort', 'up-update-busy', null) : null
}

/**
 * 更新后这个对话能不能继续：一句话，原因码认不出就只说「不会自动恢复」。
 * auto_resume = 更新后自动接回；continue_later 是旧版服务端的说法（更新后点「继续」），保留到旧服务端不再出现。
 */
export function updateAfterText(afterUpdate: 'auto_resume' | 'continue_later' | 'not_resumed', reason?: string): string {
  if (afterUpdate === 'auto_resume') return t('dev.update.row.autoResume')
  if (afterUpdate === 'continue_later') return t('dev.update.row.resume')
  switch (reason) {
    case 'shell': return t('dev.update.row.notShell')
    case 'agent_cannot_continue': return t('dev.update.row.notAgent')
    case 'action_role': return t('dev.update.row.notMember')
  }
  return t('dev.update.row.notOther')
}

/** 「已经等了 3 小时」里的那段时长；时间读不出来就返回空串（调用方不渲染这句）。 */
export function updateWaitedText(since: string | undefined, now = Date.now()): string {
  if (!since) return ''
  const ms = Date.parse(since)
  if (Number.isNaN(ms) || ms <= 0) return ''
  const min = Math.max(0, Math.floor((now - ms) / 60_000))
  if (min < 60) return min < 1 ? '' : tn('dev.update.dur.min', min)
  const hours = Math.floor(min / 60)
  if (hours < 24) return tn('dev.update.dur.hour', hours)
  return tn('dev.update.dur.day', Math.floor(hours / 24))
}

/** 详情面板里「更新」块要说的那句话的键与参数；null = 没有要说的。 */
export function machineUpdateNote(m: Pick<Machine, 'updateState' | 'updateUnavailable' | 'updateIdleSessions' | 'upgradeWaitingSessions' | 'upgradeBlockersKnown' | 'upgradePendingTarget' | 'updateScheduledUntil' | 'updateScheduleMode' | 'updateWaitingFor' | 'updateWindowUntil' | 'updateHeld'>): { key: MessageKey; params: Record<string, string | number> } | null {
  const low = belowMin(m)
  if (low) {
    const target = low.target
    if (low.cause === 'cannot_self_update') return { key: 'dev.update.minVersion.cannotSelf', params: {} }
    if (low.cause === 'update_failed') return { key: 'dev.update.minVersion.failed', params: { target } }
    return target ? { key: 'dev.update.minVersion.updating', params: { target } } : { key: 'dev.update.minVersion.preparing', params: {} }
  }
  const v = m.upgradePendingTarget ?? ''
  if (m.updateWindowUntil || m.updateState === 'window') {
    return { key: 'dev.update.window', params: { v, t: formatDateTime(m.updateWindowUntil, { year: undefined, month: undefined, day: undefined }) } }
  }
  switch (m.updateState) {
    case 'busy': {
      const n = m.upgradeBlockersKnown ? m.upgradeWaitingSessions : undefined
      if (m.updateHeld) return n ? { key: 'dev.update.held.busy', params: { n } } : { key: 'dev.update.manual.unknown', params: {} }
      return n ? { key: 'dev.update.busy', params: { n } } : { key: 'dev.update.busyUnknown', params: {} }
    }
    case 'idle':
      if (m.updateHeld) return m.updateIdleSessions ? { key: 'dev.update.held.idle', params: { n: m.updateIdleSessions } } : { key: 'dev.update.manual.unknown', params: {} }
      return m.updateIdleSessions ? { key: 'dev.update.idle', params: { n: m.updateIdleSessions } } : { key: 'dev.update.idleUnknown', params: {} }
    case 'scheduled': {
      if (m.updateScheduleMode === 'now') return { key: 'dev.update.scheduled.release', params: { v } }
      const n = new Set(m.updateWaitingFor?.filter((r) => r.scope === 'scheduled' && r.sessionId && r.code !== 'stability').map((r) => r.sessionId)).size
      const params = { v, t: formatDateTime(m.updateScheduledUntil, { year: undefined }) }
      return n ? { key: n === 1 ? 'dev.update.scheduled.waiting.one' : 'dev.update.scheduled.waiting', params: { ...params, n } } : { key: 'dev.update.scheduled', params }
    }
    case 'installing':
      return { key: 'dev.update.installing', params: { v } }
    case 'unavailable':
      switch (m.updateUnavailable) {
        case 'paused': return { key: 'dev.update.paused', params: {} }
        case 'bad_version': return { key: 'dev.update.badVersion', params: {} }
        case 'activity_unknown': return { key: 'dev.update.manual.unknown', params: {} }
        case 'offline': return null
        default: return { key: 'dev.update.manual.tooOld', params: {} }
      }
  }
  return null
}

/**
 * 详情右栏「版本」下面那一行小字：只在卡片上没有操作可点的处境（正在更新 / 要手动更新 / 暂停 / 被拦下）
 * 与 24 小时内上一次更新的结果里出现；能点的处境（忙 / 空闲 / 已排队）一律在确认框里说，右栏不占地方。
 * null = 不说。
 */
export function machineUpdateAsideLine(m: Machine, now = Date.now()): { key: MessageKey; params: Record<string, string | number> } | null {
  const badge = machineUpdateBadge(m, now)
  if (badge && badge.open === null) {
    const note = machineUpdateNote(m)
    if (note) return note
  }
  const run = m.updateLastRun
  if (run && now - Date.parse(run.finishedAt) < DAY_MS) {
    if (run.notReopened > 0) return { key: 'dev.update.result.notReopened', params: { n: run.notReopened } }
    if (run.outcome === 'not_in_time') return { key: 'dev.update.result.notInTime', params: {} }
    if (run.outcome === 'failed') return { key: 'dev.update.result.failed', params: {} }
  }
  return null
}

export function machineUpgradeBadge(m: Pick<Machine, 'upgradeStatus'>): MachineUpgradeBadge | null {
  const s = m.upgradeStatus
  if (s !== 'upgrading' && s !== 'failed' && s !== 'rolled-back' && s !== 'blocked') return null
  const b = BADGES[s]
  return { kind: s, label: t(b.key), cls: b.cls }
}

// 白名单而不是拼键：认不出的码退回通用徽标文字，从形态上保证 `upgrade.rolledBack.*` 这样的键漏不到界面上。
// 其余取值（relay 既有的「已替换、重启中」等诊断串）原样透传。
const DETAIL_KEYS: Record<string, MessageKey> = {
  'upgrade.rolledBack.payloadVanished': 'tree.upgradeRolledBackPayloadVanished',
  'upgrade.rolledBack.crashLoop': 'tree.upgradeRolledBackCrashLoop',
}

const FAILURE_KEYS: Record<NonNullable<Machine['upgradeFailure']>, MessageKey> = {
  download: 'dev.update.failed.download',
  verify: 'dev.update.failed.verify',
  permission: 'dev.update.failed.permission',
  selfcheck: 'dev.update.failed.selfcheck',
  other: 'dev.update.failed.other',
}

/** 更新失败时的整句：原因，以及什么时候再试。没有失败返回空串。 */
export function machineUpgradeFailureLine(m: Pick<Machine, 'upgradeStatus' | 'upgradeFailure' | 'upgradeRetryAt'>): string {
  if (m.upgradeStatus !== 'failed' || !m.upgradeFailure) return ''
  const why = t(FAILURE_KEYS[m.upgradeFailure] ?? FAILURE_KEYS.other)
  return m.upgradeRetryAt
    ? t('dev.update.failed.retry', { why, t: formatDateTime(m.upgradeRetryAt, { year: undefined }) })
    : why
}

export function machineUpgradeDetail(m: Pick<Machine, 'upgradeStatus' | 'upgradeDetail' | 'upgradeFailure' | 'upgradeRetryAt'>): string {
  const failure = machineUpgradeFailureLine(m)
  if (failure) return failure
  const detail = m.upgradeDetail || ''
  if (detail.startsWith('upgrade.')) {
    const key = DETAIL_KEYS[detail]
    return key ? t(key) : machineUpgradeBadge(m)?.label || ''
  }
  return detail || machineUpgradeBadge(m)?.label || ''
}
