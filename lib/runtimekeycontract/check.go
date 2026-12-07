package runtimekeycontract

import (
	"encoding/json"
	"errors"
	"regexp"

	"github.com/lumenlanai/kite/wire"
)

// ErrMissing marks an absent or invalid Check contract; consumers must fail closed.
var ErrMissing = errors.New("keytail_contract_missing")
var bindingID = regexp.MustCompile(`^rb_[A-Za-z0-9]+$`)

type Answer struct {
	Check      string                `json:"check"`
	KeyVersion *wire.AgentKeyVersion `json:"keyVersion"`
}

// Decode validates the key vault's binding response before a consumer can use it.
// Absence is never interpreted as no binding, nor as permission to use local settings.
func Decode(raw []byte) (Answer, error) {
	var answer Answer
	if json.Unmarshal(raw, &answer) != nil {
		return answer, ErrMissing
	}
	// Accept version_conflict for compatibility with older key vaults
	// that report it when their metadata mirror lags.
	switch answer.Check {
	case "ok", "not_found", "credential_missing", "binding_revoked", "ai_access_none", "account_private", "not_managed", "not_connected", "not_permitted", "version_conflict":
	default:
		return answer, ErrMissing
	}
	if answer.KeyVersion != nil && (!bindingID.MatchString(answer.KeyVersion.BindingID) || answer.KeyVersion.VaultVersion == 0) {
		return answer, ErrMissing
	}
	if answer.Check == "ok" && answer.KeyVersion == nil {
		return answer, ErrMissing
	}
	return answer, nil
}
