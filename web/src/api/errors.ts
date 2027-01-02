import { accountOptions } from '@lumenlanai/kite-web/hooks'
// 后端错误「人话化」集中口：relay 少数高危/鉴权响应体只带**裸机器码**（snake_case token，
// 如 step_up_required / unauthorized / forbidden），过去被各 API helper 直接当 Error.message 抛出、再被
// 组件原样渲染进横幅——用户看到的是 `step_up_required` 这种码，不是人话（撤销分享报错即此）。
// 本模块把裸码集中映射成用户语言；已是中文句子的 error（配额文案等）原样透出，未知裸码不外泄（回落 fallback）。
//
// 只在此一处维护「码 → 文案」，各 API helper 统一经 humanizeError 出消息，避免每处各写各的映射漂移。
import { t } from '../i18n'
import type { MessageKey } from '../i18n/messages'
import { FLOW_ERRORS } from './flowErrors'
import { parseJsonObject } from '../util/jsonObject'

// 已知裸码 → i18n key。新增后端码时**只**在这里加一行（并补 messages.ts 的 error.* 文案）。
const CODE_KEYS: Record<string, MessageKey> = {
  ...FLOW_ERRORS,
  custom_agent_invalid: 'agentCustom.err.invalid',
  custom_agent_name_taken: 'agentCustom.err.nameTaken',
  custom_agent_bin_not_found: 'agentCustom.err.binNotFound',
  custom_agent_limit: 'agentCustom.err.limit',
  input_unavailable: 'err.ws.inputUnavailable',
  input_queue_full: 'err.ws.inputUnavailable',
  operation_queue_full: 'err.ws.operationQueueFull',
  criterion_handoff_target_invalid: 'actionCodename.error.criterion_handoff_target_invalid',
  criterion_title_required: 'actionCodename.error.criterion_title_required',
  criterion_title_too_long: 'actionCodename.error.criterion_title_too_long',
  criterion_detail_too_long: 'actionCodename.error.criterion_detail_too_long',
  criterion_ref_missing: 'actionCodename.error.criterion_ref_missing',
  criterion_ref_not_found: 'actionCodename.error.criterion_ref_not_found',
  binding_project_not_found: 'actionCodename.error.binding_project_not_found',
  action_binding_invalid: 'actionCodename.error.action_binding_invalid',
  audit_invalid_since: 'audit.error.window',
  audit_invalid_until: 'audit.error.window',
  audit_window_out_of_range: 'audit.error.window',
  audit_read_limit_exceeded: 'audit.error.readLimit',
  audit_unavailable: 'audit.error',
  'notify.unavailable': 'err.notify.unavailable',
  'notify.cursor_expired': 'err.notify.unavailable',
  'notify.rate_limited': 'err.notify.unavailable',
  'notify.client_error': 'err.notify.client',
  'notify.unauthorized': 'error.unauthorized',
  'notify.insufficient_scope': 'error.forbidden',
  'notify.version_conflict': 'err.notify.unavailable',
  'notify.idempotency_conflict': 'err.notify.unavailable',
  channel_not_connected: 'notify.channels.err.notConnected',
  notify_paused: 'notify.channels.err.paused',
  delivery_failed: 'notify.channels.err.delivery',
  mcp_input_invalid: 'notify.channels.err.invalid',
  mcp_service_not_found: 'notify.channels.err.notFound',
  not_found: 'notify.channels.err.notFound',
  notify_unavailable: 'err.notify.unavailable',
  rate_limited: 'notify.channels.err.rateLimited',
  session_metadata_save_failed: 'err.session.saveFailed',
  approval_resolution_save_failed: 'err.approval.saveFailed',
  file_transfer_unavailable: 'err.file.transferUnavailable',
  file_storage_not_configured: 'err.file.storageNotConfigured',
  step_up_required: 'error.stepUpRequired',
  reenroll_requires_current_totp: 'error.reenrollTotp',
  op_password_required: 'error.opPasswordRequired',
  op_password_reset_no_phone: 'error.opPasswordResetNoPhone',
  web_entry_restricted: 'error.webEntryRestricted',
  unauthorized: 'error.unauthorized',
  forbidden: 'error.forbidden',
  same_machine_forbidden: 'error.sameMachineForbidden',
  host_carrier_required: 'error.host_carrier_required',
  host_carrier_conflict: 'error.host_carrier_conflict',
  confirmation_expired: 'error.confirmation_expired',
  confirmation_not_found: 'error.confirmation_not_found',
  authz_not_pending: 'err.authz.notPending',
  acceptance_plan_changed: 'decision.apc.changed',
  acceptance_plan_unavailable: 'decision.apc.unavailable',
  acceptance_plan_not_pending: 'error.acceptance_plan_not_pending',
  intake_not_triaged: 'error.intake_not_triaged',
  intake_lane_dispatched: 'error.intake_lane_dispatched',
  intake_merge_target_triaged: 'error.intake_merge_target_triaged',
  intake_reopen_requires_decision: 'error.intake_reopen_requires_decision',
  machine_offline: 'adminRun.err.machine_offline',
  admin_run_unsupported: 'adminRun.err.admin_run_unsupported',
  platform_unsupported: 'adminRun.err.platform_unsupported',
  extra_auth: 'adminRun.err.extra_auth',
  sudo_missing: 'adminRun.err.sudo_missing',
  shell_disabled: 'adminRun.err.shell_disabled',
  admin_run_busy: 'adminRun.err.admin_run_busy',
  run_not_openable: 'adminRun.err.run_not_openable',
  template_unavailable: 'adminRun.err.template_unavailable',
}

// 裸机器码：小写字母开头 + 仅小写字母/数字/下划线（如 step_up_required）。中文句子 / 带空格的英文句子都不命中。
function isBareCode(s: string): boolean {
  return /^[a-z][a-z0-9_.]*$/.test(s)
}

// 从后端错误响应「取出真正要展示的字符串」：
//   - 响应体是 JSON `{"error":"..."}`（flavor B：helper 直接 resp.text() 拿到整个 body）→ 取 error 字段；
//   - 否则（flavor A：helper 已解析出 body.error 串，或就是纯文本）→ 用原文。
function extractErrorField(s: string): string {
  const o = parseJsonObject(s)
  if (o && typeof o.error === 'string' && o.error.trim()) return o.error.trim()
  return s
}

// humanizeError 把后端错误串转成给人读的中文/英文消息。
//   raw：已解析出的 error 字段串，或整个响应体文本（可能是 JSON）。
//   fallback：取不到可读消息时的兜底（各 helper 传自己的业务文案，如「撤销分享失败」）。
export function humanizeError(raw: string | null | undefined, fallback: string): string {
  const s = (raw ?? '').trim()
  if (!s) return fallback
  const errStr = extractErrorField(s)
  if (!errStr) return fallback
  if (isBareCode(errStr)) {
    // 已知裸码 → 友好文案；未知裸码 → 不把码泄露给用户，回落 fallback。
    const key = CODE_KEYS[errStr] ?? accountOptions().errorKeys?.[errStr]
    return key ? t(key) : fallback
  }
  // 已是人话（中文句子 / 英文句子）→ 原样透出。
  return errStr
}

// 起会话 / 会话中途的几类失败，relay 与 daemon 只回码，话由这里按当前语言说；不带 stderr、不露码。
const SESSION_ERROR_TEXT_KEYS: Record<string, MessageKey> = {
  app_mcp_unavailable: 'err.session.appsUnavailable',
  app_mcp_partial: 'err.session.appsPartial',
  agent_probe_undetermined: 'err.session.opencodeUndetermined',
  agent_terminal_only: 'err.session.opencodeTerminalOnly',
  tools_not_attached: 'err.session.toolsNotAttached',
  agent_rate_limited: 'err.session.agentRateLimited',
  agent_quota_exhausted: 'err.session.agentQuotaExhausted',
  dsh_agent_error: 'err.session.agentError',
  dsh_prompt_key_missing: 'err.session.agentKeyMissing',
  turn_in_progress: 'err.session.turnInProgress',
  turn_mark_unavailable: 'err.session.turnMarkUnavailable',
  input_encode_failed: 'err.session.inputEncodeFailed',
  model_unsupported: 'err.session.modelUnsupported',
  effort_unsupported: 'err.session.effortUnsupported',
  turn_start_failed: 'err.session.turnStartFailed',
  codex_upgrade_required: 'err.session.codexUpgradeRequired',
  permission_mode_disabled: 'err.session.permissionDisabled',
  permission_mode_invalid: 'err.session.permissionInvalid',
  permission_mode_not_allowed: 'err.session.permissionNotAllowed',
  permission_mode_unsupported: 'err.session.permissionUnsupported',
  permission_mode_cli_unsupported: 'err.session.permissionCliUnsupported',
  permission_mode_transport_unsupported: 'err.session.permissionTransportUnsupported',
}

// Permission preflight diagnostics contain CLI flags and local settings. Render
// the stable reason in both live errors and replayed history, never raw stderr.
export function sessionErrorText(error: { code?: string; message?: string; stderrTail?: string }): string {
  const codeKey = error.code ? SESSION_ERROR_TEXT_KEYS[error.code] : undefined
  if (codeKey) return t(codeKey)
  const tail = error.stderrTail ? `\n${error.stderrTail}` : ''
  // 设备用途闸（环境机 / 生产机不开新会话）：relay 只回码，话由这里按语言说，不把服务端的中文原句露给英文界面。
  if (error.code === 'machine_kind_not_dispatchable') return t('err.session.machineKindNotDispatchable') + tail
  if (error.code === 'machine_kind_unavailable') return t('err.session.machineKindUnavailable') + tail
  return humanizeError(error.message, t('err.session.startFailed')) + tail
}
