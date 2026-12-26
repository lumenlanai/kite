// 发布步骤与验收环境接口的错误码 → 文案。新增一个码要同时在服务端的状态表里登记。
import type { MessageKey } from '../i18n/messages'

export const FLOW_ERRORS: Record<string, MessageKey> = {
  flow_invalid: 'flow.err.invalid',
  flow_version_conflict: 'flow.err.versionConflict',
  flow_plan_stale: 'flow.err.planStale',
  flow_blocked: 'flow.err.blocked',
  flow_run_active: 'flow.err.runActive',
  flow_run_ended: 'flow.err.runEnded',
  flow_rev_conflict: 'flow.err.revConflict',
  flow_action_not_allowed: 'flow.err.actionNotAllowed',
  flow_user_only: 'flow.err.userOnly',
  flow_grant_unavailable: 'flow.err.grantUnavailable',
  flow_not_found: 'flow.err.notFound',
  flow_unavailable: 'flow.err.unavailable',
  idempotency_conflict: 'flow.err.keyReused',
}
