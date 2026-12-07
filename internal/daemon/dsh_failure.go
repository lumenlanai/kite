package daemon

import (
	"encoding/json"
	"regexp"
	"strings"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/wire"
)

var dshHTTPFailure = regexp.MustCompile(`^HTTP_[0-9]+$`)

// dshFailureCode uses only the structured provider failure. An empty result
// leaves the unknown-failure fallback to the turn arbiter.
func dshFailureCode(data json.RawMessage) string {
	var decoded wire.FailureData
	if json.Unmarshal(data, &decoded) != nil || decoded.Failure == nil {
		return ""
	}
	f := decoded.Failure
	providerCode := ""
	for _, code := range wire.DSRProviderFailureCodes() {
		if f.Code == code {
			providerCode = code
			break
		}
	}
	if dshHTTPFailure.MatchString(f.Code) {
		providerCode = f.Code
	}
	switch {
	case providerCode == wire.DSRProviderQuota || providerCode == wire.DSRProviderAccountQuota || f.Status == 402:
		return wire.DSRErrorAgentQuotaExhausted
	case providerCode == wire.DSRProviderAuth || providerCode == wire.DSRProviderInvalidCredential || f.Status == 401 || f.Status == 403:
		return wire.DSRErrorAgentAuthFailed
	case providerCode == wire.DSRProviderMissingCredential:
		return wire.DSRErrorAgentKeyMissing
	case providerCode == wire.DSRProviderRateLimit || f.Status == 429:
		return wire.DSRErrorAgentRateLimited
	case providerCode == wire.DSRProviderContextWindowExceeded:
		return wire.DSRErrorAgentContextFull
	case providerCode == wire.DSRProviderInvalidRequest || f.Status == 400 || f.Status == 413:
		return wire.DSRErrorAgentRequestRejected
	case providerCode == wire.DSRProviderUnsupportedContent:
		return wire.DSRErrorAgentImageUnsupported
	case providerCode == wire.DSRProviderTimeout || providerCode == wire.DSRProviderTransport:
		return wire.DSRErrorAgentNetworkError
	case providerCode == wire.DSRProviderEmptyResponse:
		return wire.DSRErrorAgentEmptyResponse
	case providerCode == wire.DSRProviderServer || f.Status >= 500 || dshHTTPFailure.MatchString(providerCode):
		return wire.DSRErrorAgentServiceUnavailable
	default:
		return ""
	}
}

// dshFailureFact keeps the ACP envelope for the arbiter. Diagnostic messages
// are never forwarded; the arbiter filters the raw data before emitting it.
func dshFailureFact(e *acp.Error) *wire.TurnFailure {
	if e == nil || e.Code != -32603 {
		return nil
	}
	var data wire.FailureData
	if json.Unmarshal(e.Data, &data) != nil || data.Failure == nil || data.Failure.Code == "" {
		return nil
	}
	return &wire.TurnFailure{Code: e.Code, Data: append(json.RawMessage(nil), e.Data...)}
}

// Session invalidity is a separate ACP lifecycle condition, not a turn failure classification.
func dshSessionInvalid(e *acp.Error) bool {
	if e == nil {
		return false
	}
	m := strings.ToLower(e.Message)
	return strings.Contains(m, "session not found") || strings.Contains(m, "invalid session") || strings.Contains(m, "unknown session")
}

// dshStoreTurnFailure is the DF-to-TA handoff. TA consumes these fields once
// and applies the output whitelist before emitting any failure data.
func dshStoreTurnFailure(turn *dshTurn, e *acp.Error) string {
	failure := dshFailureFact(e)
	code := ""
	if failure != nil {
		code = dshFailureCode(failure.Data)
	}
	if turn != nil {
		turn.failure = failure
		turn.errorCode = code
	}
	return code
}
