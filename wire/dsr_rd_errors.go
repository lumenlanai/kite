package wire

const (
	DSRErrorRuntimeMissing          = "runtime_missing"
	DSRErrorRuntimeUnsupported      = "runtime_unsupported"
	DSRErrorRuntimeInstalling       = "runtime_installing"
	DSRErrorDaemonUpdateRequired    = "daemon_update_required"
	DSRErrorClientOutdated          = "client_outdated"
	DSRErrorKeyMissing              = "key_missing"
	DSRErrorKeyPresenceRequired     = "key_presence_required"
	DSRErrorKeyInvalid              = "key_invalid"
	DSRErrorQuotaExhausted          = "quota_exhausted"
	DSRErrorCheckUnavailable        = "check_unavailable"
	DSRErrorCatalogUnavailable      = "catalog_unavailable"
	DSRErrorKeySyncPending          = "key_sync_pending"
	DSRErrorKeyNotAllowed           = "key_not_allowed"
	DSRErrorKeyNotAssigned          = "key_not_assigned"
	DSRErrorRuntimeGuardUnavailable = "runtime_guard_unavailable"
	DSRErrorKeyPlatformUnsupported  = "key_platform_unsupported"
)

func dsrRDErrors() []string {
	return []string{DSRErrorRuntimeMissing, DSRErrorRuntimeUnsupported, DSRErrorRuntimeInstalling, DSRErrorDaemonUpdateRequired, DSRErrorClientOutdated, DSRErrorKeyMissing, DSRErrorKeyPresenceRequired, DSRErrorKeyInvalid, DSRErrorQuotaExhausted, DSRErrorCheckUnavailable, DSRErrorCatalogUnavailable, DSRErrorKeySyncPending, DSRErrorKeyNotAllowed, DSRErrorKeyNotAssigned, DSRErrorRuntimeGuardUnavailable, DSRErrorKeyPlatformUnsupported}
}
