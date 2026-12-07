//go:build !linux && !darwin

package daemon

import (
	"errors"
	"net"
	"time"
)

// mcpPeerCredSupported：Windows 等平台没有可用的 unix socket 对端凭据，身份只靠会话密钥。
const mcpPeerCredSupported = false

func mcpPeerCred(*net.UnixConn) (mcpPeer, error) {
	return mcpPeer{}, errors.New("peer credentials unsupported")
}

func mcpPeerUIDAllowed(int) bool { return true }

func mcpParentPID(int) (int, bool) { return 0, false }

func mcpProcStartTime(int) (time.Time, bool) { return time.Time{}, false }
