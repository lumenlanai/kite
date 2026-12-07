package relay

import (
	"context"
	"database/sql"
	"encoding/base64"
	"errors"
	"sync"
	"time"

	"github.com/lumenlanai/kite/ext"
	kitids "github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/wire"
)

type personalVaultStorage interface {
	vaultDB() *sql.DB
	updateCards(context.Context, string, func(*agentKeyOwner) error, func(*sql.Tx) error) (agentKeyOwner, error)
}

type personalKeyVault struct {
	cards   personalVaultStorage
	box     *SecretBox
	mu      sync.Mutex
	pending map[string]personalRelease
}

type personalRelease struct {
	owner, boot string
	version     wire.AgentKeyVersion
	expires     time.Time
}

func newPersonalKeyVault(cards personalVaultStorage, box *SecretBox) *personalKeyVault {
	return &personalKeyVault{cards: cards, box: box, pending: make(map[string]personalRelease)}
}

func (v *personalKeyVault) Release(ctx context.Context, owner, binding string, body ext.AgentKeyReleaseBody) (runtimeReleased, error) {
	if !v.writable() {
		return runtimeReleased{}, errVaultKeyUnavailable
	}
	var ciphertext []byte
	var version uint64
	err := v.cards.vaultDB().QueryRowContext(ctx, `SELECT ciphertext,vault_version FROM personal_agent_key_vault WHERE owner=? AND agent='deepseek' AND binding_id=? AND ciphertext IS NOT NULL`, owner, binding).Scan(&ciphertext, &version)
	if errors.Is(err, sql.ErrNoRows) {
		return runtimeReleased{}, &runtimeKeytailError{Code: "superseded"}
	}
	if err != nil {
		return runtimeReleased{}, err
	}
	plain, err := v.box.Open(ciphertext)
	if err != nil {
		return runtimeReleased{}, errVaultKeyUnavailable
	}
	defer clear(plain)
	encoding := base64.RawURLEncoding
	pk, err := encoding.DecodeString(body.RecipientPK)
	if err != nil {
		return runtimeReleased{}, errAgentKeyInvalid
	}
	id := "sr_" + kitids.RandomHex(16)
	aad, err := secrethpke.RuntimeAAD(id, owner, binding, version, version, body.Source.MachineID, body.Source.MachineEpoch, body.BootID, body.ReqID)
	if err != nil {
		return runtimeReleased{}, err
	}
	enc, ct, err := secrethpke.Seal(pk, []byte(secrethpke.RuntimeInfo), aad, plain)
	if err != nil {
		return runtimeReleased{}, err
	}
	now := time.Now()
	expires := now.Add(time.Minute)
	v.mu.Lock()
	for k, r := range v.pending {
		if !now.Before(r.expires) {
			delete(v.pending, k)
		}
	}
	v.pending[id] = personalRelease{owner: owner, boot: body.BootID, version: wire.AgentKeyVersion{BindingID: binding, VaultVersion: version}, expires: expires}
	v.mu.Unlock()
	return runtimeReleased{ReleaseID: id, AuthSeq: version, ItemGeneration: version, ExpiresAt: expires.Unix(), Sealed: &wire.AgentKeySealed{Suite: secrethpke.SuiteID, Enc: encoding.EncodeToString(enc), Ct: encoding.EncodeToString(ct)}}, nil
}

func (v *personalKeyVault) Confirm(ctx context.Context, owner, id, boot string) (runtimeConfirmed, error) {
	v.mu.Lock()
	r, ok := v.pending[id]
	v.mu.Unlock()
	if !ok || r.owner != owner || r.boot != boot || !time.Now().Before(r.expires) {
		return runtimeConfirmed{}, &runtimeKeytailError{Code: "superseded"}
	}
	state, err := v.State(ctx, owner)
	if err != nil {
		return runtimeConfirmed{}, err
	}
	if !equalKeyVersion(state.KeyVersion, &r.version) {
		return runtimeConfirmed{}, &runtimeKeytailError{Code: "superseded"}
	}
	return runtimeConfirmed{Status: "delivered", DeliveredAt: time.Now().Unix(), HardExpiresAt: r.expires.Unix()}, nil
}

func (v *personalKeyVault) Close(_ context.Context, owner, id, _ string) error {
	v.mu.Lock()
	defer v.mu.Unlock()
	if r, ok := v.pending[id]; ok && r.owner == owner {
		delete(v.pending, id)
	}
	return nil
}

// Inspect the selected vault so routes, MCP and machine negotiation share the same source.
func (a *App) personalVault() *personalKeyVault {
	if a.agentKeys == nil {
		return nil
	}
	vault, _ := a.agentKeys.kt.(*personalKeyVault)
	return vault
}
