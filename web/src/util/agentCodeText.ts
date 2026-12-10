import { t, type MessageKey } from '../i18n'

const permissionKinds: Readonly<Record<string, MessageKey>> = {
  ask: 'agentPerm.kind.ask',
  plan: 'agentPerm.kind.plan',
  read_only: 'agentPerm.kind.read_only',
  accept_edits: 'agentPerm.kind.accept_edits',
  workspace_write: 'agentPerm.kind.workspace_write',
  auto: 'agentPerm.kind.auto',
  no_prompt: 'agentPerm.kind.no_prompt',
  allow_all: 'agentPerm.kind.allow_all',
}

const permissionLimits: Readonly<Record<string, MessageKey>> = {
  no_suggested_commands: 'agentPerm.limit.no_suggested_commands',
  sandbox_kept: 'agentPerm.limit.sandbox_kept',
  blocks_dangerous: 'agentPerm.limit.blocks_dangerous',
  builtin_tools_only: 'agentPerm.limit.builtin_tools_only',
}

const quotaReasons: Readonly<Record<string, MessageKey>> = {
  local_billing: 'sayHi.quota.local_billing',
  no_unified_quota: 'sayHi.quota.no_unified_quota',
  not_exported: 'sayHi.quota.not_exported',
}

const sayHiReasons: Readonly<Record<string, MessageKey>> = {
  billing_risk: 'sayHi.notOffered.billing_risk',
  one_shot: 'sayHi.notOffered.one_shot',
}

function codeKey(keys: Readonly<Record<string, MessageKey>>, code?: string): MessageKey | undefined {
  return code !== undefined && Object.prototype.hasOwnProperty.call(keys, code) ? keys[code] : undefined
}

export function permKindText(kind?: string): string | undefined {
  const key = codeKey(permissionKinds, kind)
  return key ? t(key) : undefined
}

export function permLimitText(limit?: string): string | undefined {
  const key = codeKey(permissionLimits, limit)
  return key ? t(key) : undefined
}

export function quotaReasonText(read?: string, reason?: string): string {
  if (read === 'yes') return t('sayHi.quota.yes')
  return t((read === 'no' ? codeKey(quotaReasons, reason) : undefined) ?? 'sayHi.quotaUnavailable')
}

export function sayHiReasonText(reason?: string): string {
  return t(codeKey(sayHiReasons, reason) ?? 'sayHi.notOfferedGeneric')
}

export function loginHintText(where?: string, command?: string): string {
  if (command?.trim()) {
    if (where === 'tui') return t('modelStop.loginHint.tui', { command })
    if (where === 'shell') return t('modelStop.loginHint.shell', { command })
  }
  return t('modelStop.loginHint.generic')
}
