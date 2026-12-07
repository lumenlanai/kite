package ext

import (
	"context"

	"github.com/lumenlanai/kite/wire"
)

// SSHServersFeature enables SSH servers for an edition. The default is off.
type SSHServersFeature interface {
	SSHServers() bool
}

// SSHServerPolicy supplies access to team and organization SSH servers.
// The core always handles personal servers.
type SSHServerPolicy interface {
	Access(ctx context.Context, actor string, server SSHServer) (wire.SSHServerAccess, error)
	CanCreate(ctx context.Context, actor string, scope wire.SSHServerScope) (bool, error)
	VisibleServerIDs(ctx context.Context, actor string) ([]string, error)
}

// SSHServer contains the facts an edition needs to evaluate access.
type SSHServer struct {
	ID        string
	Scope     wire.SSHServerScope
	CreatedBy string
	State     string
	Version   uint64
}
