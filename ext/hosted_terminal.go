package ext

import (
	"context"

	"github.com/lumenlanai/kite/wire"
)

// HostedTerminalProvider opens terminals whose I/O is handled by the relay.
type HostedTerminalProvider interface {
	Claims(serverID string) bool
	Authorize(ctx context.Context, actor, serverID string, sessionOperated bool) *Denial
	Open(ctx context.Context, req HostedTerminalRequest) (HostedTerminal, *Denial)
}

type HostedTerminalRequest struct {
	SessionID string
	ServerID  string
	Actor     string
	Cols      int
	Rows      int
}

type HostedTerminal interface {
	Target() wire.TerminalTarget
	Write(data []byte) error
	Resize(cols, rows int) error
	Close() error
	Output() <-chan []byte
	Done() <-chan HostedTerminalExit
}

type HostedTerminalExit struct {
	Code   int
	Reason string
}

// HostedTerminalHost rechecks active sessions after authorization changes.
type HostedTerminalHost interface {
	ReauthorizeMember(memberID string)
	ReauthorizeServer(serverID string)
}
