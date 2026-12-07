package wire

const (
	DSRErrorAgentQuotaExhausted      = "agent_quota_exhausted"
	DSRErrorAgentAuthFailed          = "agent_auth_failed"
	DSRErrorAgentKeyMissing          = "agent_key_missing"
	DSRErrorAgentKeyPresenceRequired = "agent_key_presence_required"
	DSRErrorAgentRateLimited         = "agent_rate_limited"
	DSRErrorAgentContextFull         = "agent_context_full"
	DSRErrorAgentRequestRejected     = "agent_request_rejected"
	DSRErrorAgentImageUnsupported    = "agent_image_unsupported"
	DSRErrorAgentServiceUnavailable  = "agent_service_unavailable"
	DSRErrorAgentNetworkError        = "agent_network_error"
	DSRErrorAgentEmptyResponse       = "agent_empty_response"
)

func dsrDFErrors() []string {
	return []string{DSRErrorAgentQuotaExhausted, DSRErrorAgentAuthFailed, DSRErrorAgentKeyMissing, DSRErrorAgentKeyPresenceRequired, DSRErrorAgentRateLimited, DSRErrorAgentContextFull, DSRErrorAgentRequestRejected, DSRErrorAgentImageUnsupported, DSRErrorAgentServiceUnavailable, DSRErrorAgentNetworkError, DSRErrorAgentEmptyResponse}
}

const (
	DSRProviderQuota                 = "QUOTA"
	DSRProviderAccountQuota          = "ACCOUNT_QUOTA"
	DSRProviderAuth                  = "AUTH"
	DSRProviderInvalidCredential     = "INVALID_CREDENTIAL"
	DSRProviderMissingCredential     = "MISSING_CREDENTIAL"
	DSRProviderRateLimit             = "RATE_LIMIT"
	DSRProviderContextWindowExceeded = "CONTEXT_WINDOW_EXCEEDED"
	DSRProviderInvalidRequest        = "INVALID_REQUEST"
	DSRProviderUnsupportedContent    = "UNSUPPORTED_CONTENT"
	DSRProviderServer                = "SERVER"
	DSRProviderTimeout               = "TIMEOUT"
	DSRProviderTransport             = "TRANSPORT"
	DSRProviderEmptyResponse         = "EMPTY_RESPONSE"
)

func DSRProviderFailureCodes() []string {
	return []string{DSRProviderQuota, DSRProviderAccountQuota, DSRProviderAuth, DSRProviderInvalidCredential, DSRProviderMissingCredential, DSRProviderRateLimit, DSRProviderContextWindowExceeded, DSRProviderInvalidRequest, DSRProviderUnsupportedContent, DSRProviderServer, DSRProviderTimeout, DSRProviderTransport, DSRProviderEmptyResponse}
}
