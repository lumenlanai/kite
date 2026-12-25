// 装插件、更新插件没办成的原因：插件页与「等你决定」的确认卡都从这一张表取，同一件事两处说法一致。
import { t, type MessageKey } from '../i18n'

export const PLUGIN_ERRORS: Record<string, MessageKey> = {
  plugin_dependency_unavailable: 'plugins.err.dependencyUnavailable',
  plugin_dependency_nested: 'plugins.err.dependencyNested',
  plugin_dependency_update_first: 'plugins.err.dependencyUpdateFirst',
  plugin_prefix_taken: 'plugins.err.nameTaken',
  plugin_unavailable: 'plugins.err.unavailable',
  plugin_already_installed: 'plugins.err.alreadyInstalled',
  plugin_disabled: 'plugins.err.disabled',
  machine_offline: 'plugins.err.machineOffline',
  machine_outdated: 'plugins.err.machineOutdated',
  plugin_preview_stale: 'plugins.err.previewStale',
  plugin_protocol_unsupported: 'plugins.fail.needLatest',
  plugin_requires_unsupported: 'plugins.fail.needLatest',
  plugin_run_location_not_allowed: 'plugins.err.runLocation',
  plugin_revoked: 'plugins.need.revoked',
  plugin_signature_invalid: 'plugins.err.damaged',
  plugin_package_mismatch: 'plugins.err.damaged',
  plugin_local_unreadable: 'plugins.err.localUnreadable',
  plugin_app_uses_forbidden: 'plugins.err.unsupported',
  plugin_kind_unsupported: 'plugins.err.unsupported',
}

/** 认不得的码给空串，由调用处说通用的话。 */
export const pluginErrorText = (code: string): string => (PLUGIN_ERRORS[code] ? t(PLUGIN_ERRORS[code]) : '')
