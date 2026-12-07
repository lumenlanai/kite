package journey

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"

	"github.com/lumenlanai/kite/lib/cryptobox"
)

var ErrAccountDeleted = errors.New("journey account was deleted")

// Codec applies the configured journey storage codec. Its zero value stores JSON.
type Codec struct{ box *cryptobox.SecretBox }

func NewCodec(box *cryptobox.SecretBox) Codec { return Codec{box: box} }

func Hash(data []byte) string {
	sum := sha256.Sum256(data)
	return hex.EncodeToString(sum[:])
}

func (c Codec) Seal(value any) ([]byte, error) {
	raw, err := json.Marshal(value)
	if err != nil || c.box == nil {
		return raw, err
	}
	return c.box.Seal(raw)
}

func (c Codec) Open(raw []byte, value any) error {
	if c.box != nil {
		decoded, err := c.box.Open(raw)
		if err != nil {
			return err
		}
		raw = decoded
	}
	return json.Unmarshal(raw, value)
}

// AccountScope serializes operations affecting an account's journey history.
type AccountScope interface {
	WithAccount(ctx context.Context, user string, deleting bool, fn func(AccountTx) error) error
}

// VisitStore shares the account scope and storage codec with visit writers.
type VisitStore interface {
	AccountScope
	JourneyStorageCodec() Codec
}

// AccountTx is valid while the account scope is held. Transaction returns nil
// when the in-memory store is in use.
type AccountTx interface {
	Transaction() *sql.Tx
	RequirePerson() error
	Evidence(id string) (Event, error)
	DeleteVisitEvents(ids []string) error
	DeleteAccount() error
}
