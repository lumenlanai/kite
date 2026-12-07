package ext

import "errors"

// 团队插件与公网插件都会回的错误码。码值是对外契约（网页按码出话），只挪位置、不改值。
const (
	ContainerChannelUnavailable = "container_channel_unavailable"
	FeatureUnavailable          = "feature_unavailable"
	ServerBusy                  = "server_busy"
	ServerCheckinInvalid        = "server_checkin_invalid"
	EnrollCodeInvalid           = "enroll_code_invalid"
)

const (
	ContainerAccountUnavailable = "container_account_unavailable"
	ContainerArchived           = "container_archived"
	ContainerBusy               = "container_busy"
	ContainerChannelUnsupported = "container_channel_unsupported"
	ContainerKeyMissing         = "container_key_missing"
	ContainerNameTaken          = "container_name_taken"
	ContainerNotStopped         = "container_not_stopped"
	ContainerPhoneRequired      = "container_phone_required"
	ContainerQuotaExceeded      = "container_quota_exceeded"
	ContainerSaveFailed         = "container_save_failed"
	ContainerStartFailed        = "container_start_failed"
	RunInputFailed              = "run_input_failed"
	RunLost                     = "run_lost"
	RunStartFailed              = "run_start_failed"
	RunTimeout                  = "run_timeout"
)

// ErrMachineTargetNotFound marks a missing or unavailable identity target.
var ErrMachineTargetNotFound = errors.New("target_not_found")
