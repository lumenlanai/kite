package relay

import (
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/wire"
)

type agentKeyCardRecord struct {
	SavedVersion *wire.AgentKeyVersion `json:",omitempty"` // receipt for an individual fill card
	Baseline     *wire.AgentKeyVersion // captured keyVersion for fill-card completion
	Version      int                   // v2 records use keyVersion-derived targets; old pending cards expire on decode
	Card         *agentKeyDecision
	Caller       string
	Invocation   *agentKeyInvocation
	ID           string
	Kind         string // card, fill, direct receipt, invocation, or retry
	BindingID    string
	Digest       string
	State        string // card/receipt lifecycle only
	Receipt      string
	Result       string
	ExpiresAt    time.Time
}

// The persistent owner row contains decision cards and idempotency only.
// Authorization answers live exclusively in agentKeyService's one-minute cache.
type agentKeyOwner struct {
	Operations map[string]agentKeyCardRecord
}

type agentKeyMachine struct {
	ID       string
	Owner    string
	Epoch    uint64
	BootID   string
	Notified bool
}

func newAgentKeyOwner() agentKeyOwner {
	return agentKeyOwner{Operations: map[string]agentKeyCardRecord{}}
}

func cloneAgentKeyOwner(in agentKeyOwner) agentKeyOwner {
	raw, _ := json.Marshal(in)
	out := newAgentKeyOwner()
	_ = json.Unmarshal(raw, &out)
	return out
}
