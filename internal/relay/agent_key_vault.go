package relay

import (
	"errors"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/runtimekeycontract"
)

type runtimeReleased = ext.RuntimeReleased
type runtimeConfirmed = ext.RuntimeConfirmed
type runtimeRetired = ext.RuntimeRetired
type runtimeKeytailError = ext.RuntimeKeytailError

func runtimeSupportReason(err error) string {
	if errors.Is(err, runtimekeycontract.ErrMissing) {
		return "keytail_contract_missing"
	}
	var rejection *runtimeKeytailError
	if errors.As(err, &rejection) {
		switch rejection.Code {
		case "keytail_not_configured":
			return "keytail_not_configured"
		case "keytail_contract_missing", "contract_error":
			return "keytail_contract_missing"
		case "insufficient_scope":
			return "scope_missing"
		}
	}
	return "keytail_unreachable"
}
