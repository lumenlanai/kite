package relay

import "github.com/lumenlanai/kite/ext"

// 后端运营事件名须与平台的 pkg/opsevents/registry.go 注册表一一对应，
// 否则 ingest 逐条 rejected(unregistered_event)。
const (
	opsEventMachineEnroll       = "machine_enroll"
	opsEventSessionStart        = "session_start"
	opsEventSessionEnd          = "session_end"
	opsEventDaemonUpgradeResult = "daemon_upgrade_result"
)

// opsEvent 对齐 platform ops-client Event DTO（json tag 一致）。EventTime 序列化即 RFC3339。
type opsEvent = ext.OpsEvent
