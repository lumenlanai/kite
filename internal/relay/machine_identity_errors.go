package relay

// Machine identity errors are stable API codes.
const (
	MachineIdentityMachineOnline        = "machine_online"         // The operation requires an offline computer.
	MachineIdentityRetired              = "identity_retired"       // The derived identity has been retired.
	MachineIdentityMergeInvalidInto     = "merge_invalid_into"     // The merge destination cannot be used.
	MachineIdentityMergeForeignToken    = "merge_foreign_token"    // A computer has an active token owned by another account.
	MachineIdentityPreviewStale         = "preview_stale"          // The preview no longer matches current state.
	MachineIdentityDecisionRequiresUser = "decision_requires_user" // The decision must be confirmed by the user.
	MachineIdentityInvalidConfirmation  = "invalid_confirmation"   // The confirmation is invalid or expired.
	MachineIdentityTargetNotFound       = "target_not_found"       // The target is absent or unavailable to this owner.
	MachineIdentityRequestUnavailable   = "request_unavailable"    // The operation is temporarily unavailable.
	MachineIdentityAlreadyMerged        = "already_merged"         // The requested merge is already complete.
)
