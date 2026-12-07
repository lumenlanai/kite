package ext

import (
	"context"
	"regexp"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// AgentKeyPeer is the socket captured for a runtime key exchange.
type AgentKeyPeer struct {
	ID, Owner, Name, Boot string
	Epoch                 uint64
	V2                    bool
	Send                  func(wire.Frame) bool
	Current               func() bool
}

func (p *AgentKeyPeer) Reply(kind wire.Type, body any) bool {
	if !p.Current() {
		return false
	}
	f, err := wire.NewFrame(kind, body)
	return err == nil && p.Send(f)
}

// AgentKeyVault is the source of saved runtime key state and releases.
type AgentKeyVault interface {
	State(context.Context, string) (AgentKeyVaultState, error)
	Release(context.Context, string, string, AgentKeyReleaseBody) (RuntimeReleased, error)
	Confirm(context.Context, string, string, string) (RuntimeConfirmed, error)
	Close(context.Context, string, string, string) error
	Revoke(context.Context, string, string, uint64) (RuntimeRetired, error)
}

type AgentKeyVaultProvider interface {
	AgentKeyVault(AgentKeyVaultConfig, *zap.Logger) AgentKeyVault
}

type AgentKeyVaultConfig struct {
	Production      bool
	SecretService   SecretServiceConfig
	EditionSettings any
	FirstParty      FirstPartyTickets
}

type RuntimeBackgroundTickets interface {
	GetRuntimeBackgroundFresh(context.Context, string, string) (FirstPartyTicket, error)
}

type AgentKeyVaultState struct {
	PersonalCode string                `json:"-"`
	Check        string                `json:"check"`
	KeyVersion   *wire.AgentKeyVersion `json:"keyVersion"`
	Contract     string                `json:"contract"`
	Tier         string                `json:"accountTier"`
	Connected    bool                  `json:"connected"`
	Consistent   bool                  `json:"consistent"`
	Binding      *AgentKeyVaultBinding `json:"binding"`
}

type AgentKeyVaultBinding struct {
	ID           string `json:"id"`
	State        string `json:"state"`
	AuthSeq      uint64 `json:"authSeq"`
	CredentialID string `json:"credentialId"`
	VaultVersion uint64 `json:"vaultVersion"`
	UpdatedAt    int64  `json:"updatedAt"`
}

type AgentKeyReleaseBody struct {
	ReqID       string                `json:"reqId"`
	RecipientPK string                `json:"recipientPk"`
	Verifier    string                `json:"verifier"`
	Locator     string                `json:"locator"`
	BootID      string                `json:"bootId"`
	Source      AgentKeyReleaseSource `json:"source"`
}

type AgentKeyReleaseSource struct {
	MachineID    string `json:"machineId"`
	MachineName  string `json:"machineName"`
	MachineEpoch uint64 `json:"machineEpoch"`
}

func (AgentKeyReleaseBody) String() string   { return "runtimeReleaseBody{redacted}" }
func (AgentKeyReleaseBody) GoString() string { return "runtimeReleaseBody{redacted}" }

type RuntimeKeytailError struct {
	Check             string
	Status            int
	Code              string
	Current           uint64
	RetryAfterSeconds int
}

func (e *RuntimeKeytailError) Error() string { return "runtime_keytail:" + e.Code }

var runtimeBindingID = regexp.MustCompile(`^rb_[A-Za-z0-9]+$`)
var runtimeReleaseID = regexp.MustCompile(`^sr_[A-Za-z0-9]+$`)
var runtimeRequestID = regexp.MustCompile(`^rk_[A-Za-z0-9]+$`)

func ValidRuntimeBindingID(id string) bool { return runtimeBindingID.MatchString(id) }
func ValidRuntimeReleaseID(id string) bool { return runtimeReleaseID.MatchString(id) }
func ValidRuntimeRequestID(id string) bool { return runtimeRequestID.MatchString(id) }
