package ext

import (
	"context"
	"errors"

	"github.com/lumenlanai/kite/wire"
)

var ErrGroupAccessDenied = errors.New("group_access_denied")

type GroupPrincipal struct {
	PrincipalID string
	DisplayName string
	Via         string
}

type GroupAccess interface {
	AdmitHuman(ctx context.Context, owner, groupID string, who GroupPrincipal) (GroupPrincipal, error)
	CanAccess(ctx context.Context, owner, groupID, principalID, op string) error
}

type GroupAccessProvider interface {
	GroupAccess() GroupAccess
}

type GroupHumanPort interface {
	AddHuman(ctx context.Context, owner, groupID string, who GroupPrincipal) (memberID string, err error)
	PostAsHuman(ctx context.Context, owner, groupID, principalID, text string, mentions []string, idemKey string) (seq int64, err error)
	ReadAsHuman(ctx context.Context, owner, groupID, principalID string, afterSeq int64, limit int) ([]wire.GroupMessageView, error)
}
