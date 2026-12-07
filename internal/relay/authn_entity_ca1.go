package relay

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/relay/cache"
)

type ca1AuthKey struct{ Kind, ID string }
type ca1AuthValue struct {
	Token         MachineToken
	Tokens        []MachineToken
	Owner, Reason string
	Scope         MachineScope
	IDs           []string
	Flag          bool
}

func cloneCA1[T any](v T) T {
	b, _ := json.Marshal(v)
	var out T
	_ = json.Unmarshal(b, &out)
	return out
}
func cloneCA1Scope(v MachineScope) MachineScope { return cloneCA1(v) }
func (a *mysqlAuthn) bindCA1(r *cache.Registry) {
	a.entity = cache.NewEntity(r, cache.EntitySpec[ca1AuthKey, ca1AuthValue]{Name: "ca1.authn.tokens", Table: "machine_tokens", Owner: func(ca1AuthKey) string { return "" }, MaxEntries: 4096, NegativeTTL: time.Second, Load: func(ctx context.Context, k ca1AuthKey) (v ca1AuthValue, found bool, err error) {
		switch k.Kind {
		case "verify":
			v.Token, err = a.loadCA1Verify(ctx, k.ID)
		case "owner":
			v.Owner, v.Flag, err = a.loadCA1OwnerOfChecked(ctx, k.ID)
		case "scope":
			v.Scope, v.Flag, err = a.loadCA1ScopeOfChecked(ctx, k.ID)
		case "list":
			v.Tokens, err = a.loadCA1ListChecked(ctx)
		case "ids":
			v.IDs, err = a.loadCA1MachineIDsForOwnerChecked(ctx, k.ID)
		case "removed":
			v.Flag, err = a.loadCA1IsRemovedToken(ctx, k.ID)
		case "reason":
			v.Reason, err = a.loadCA1identityRejectReason(ctx, k.ID)
		}
		return v, err == nil, err
	}, OnInvalidate: func(ca1AuthKey) {
		a.entity.InvalidateOwner("")
		if a.afterCA1Write != nil {
			a.afterCA1Write()
		}
	}})
}

// Identity is unknown before token lookup. These anonymous-key indexes are bounded;
// a write or owner purge drops them all, including in-flight fills, rather than
// keeping an extra token-to-owner cache outside the common layer.
func (a *mysqlAuthn) readCA1(kind, id string) (ca1AuthValue, error) {
	ctx, cancel := a.queryCtx()
	defer cancel()
	v, _, err := a.entity.Get(ctx, ca1AuthKey{kind, id})
	return cloneCA1(v), err
}
func (a *mysqlAuthn) Verify(token string) (MachineToken, error) {
	v, err := a.readCA1("verify", token)
	return v.Token, err
}
func (a *mysqlAuthn) OwnerOfChecked(id string) (string, bool, error) {
	v, err := a.readCA1("owner", id)
	return v.Owner, v.Flag, err
}
func (a *mysqlAuthn) ScopeOfChecked(id string) (MachineScope, bool, error) {
	v, err := a.readCA1("scope", id)
	return v.Scope, v.Flag, err
}
func (a *mysqlAuthn) ListChecked() ([]MachineToken, error) {
	v, err := a.readCA1("list", "")
	return v.Tokens, err
}
func (a *mysqlAuthn) MachineIDsForOwnerChecked(owner string) ([]string, error) {
	v, err := a.readCA1("ids", owner)
	return v.IDs, err
}
func (a *mysqlAuthn) IsRemovedToken(token string) bool {
	v, err := a.readCA1("removed", token)
	return err == nil && v.Flag
}
func (a *mysqlAuthn) IdentityRejectReason(token string) (string, error) {
	v, err := a.readCA1("reason", token)
	return v.Reason, err
}
func (a *mysqlAuthn) writeCA1(id string, fn func(context.Context) error) error {
	ctx, cancel := a.queryCtx()
	defer cancel()
	return a.entity.Write(ctx, ca1AuthKey{"write", id}, fn)
}
func (a *mysqlAuthn) IssueOwnedChecked(id, owner string, scope MachineScope) (out MachineToken, err error) {
	err = a.writeCA1(id, func(ctx context.Context) error {
		out, err = a.loadCA1IssueOwnedChecked(ctx, id, owner, scope)
		return err
	})
	return
}
func (a *mysqlAuthn) BindOwnerChecked(id, owner string) (out bool, err error) {
	err = a.writeCA1(id, func(ctx context.Context) error { out, err = a.loadCA1BindOwnerChecked(ctx, id, owner); return err })
	return
}
func (a *mysqlAuthn) UpdateScopeChecked(id string, scope MachineScope) (out bool, err error) {
	err = a.writeCA1(id, func(ctx context.Context) error { out, err = a.loadCA1UpdateScopeChecked(ctx, id, scope); return err })
	return
}
func (a *mysqlAuthn) RevokeChecked(id string) (out bool, err error) {
	err = a.writeCA1(id, func(ctx context.Context) error { out, err = a.loadCA1RevokeChecked(ctx, id); return err })
	return
}
func (a *mysqlAuthn) RemoveChecked(id string) (out bool, err error) {
	err = a.writeCA1(id, func(ctx context.Context) error { out, err = a.loadCA1RemoveChecked(ctx, id); return err })
	return
}
func ca1UnwrapAuthn(a Authn) *mysqlAuthn {
	if c, ok := a.(*cachedAuthn); ok {
		return ca1UnwrapAuthn(c.inner)
	}
	v, _ := a.(*mysqlAuthn)
	return v
}
