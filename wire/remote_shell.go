package wire

import "time"

// Remote shell limits are shared by both MCP entry points, relay and daemon.
const (
	CapRemoteShellV2            = "remote-shell.v2"
	RemoteShellDefaultTimeout   = time.Minute
	RemoteShellMaxTimeout       = time.Hour
	RemoteShellLegacyMaxTimeout = 10 * time.Minute
	RemoteShellReplySlack       = 20 * time.Second
)

// RemoteShellTimeout clamps before multiplying, so even hostile int64 input cannot overflow.
func RemoteShellTimeout(ms int64) time.Duration {
	if ms <= 0 {
		return RemoteShellDefaultTimeout
	}
	if ms >= RemoteShellMaxTimeout.Milliseconds() {
		return RemoteShellMaxTimeout
	}
	return time.Duration(ms) * time.Millisecond
}
