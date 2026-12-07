//go:build windows

package daemon

import "time"

// Windows 的临时目录本来就按用户隔开，会话也不走这条注入，不做清理（见 tmp_recycle_other.go）。
const mcpStaleConfigAge = 10 * time.Minute
