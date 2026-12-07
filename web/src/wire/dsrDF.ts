export type DSRDFWireType = never
export const DSR_DF_ERROR_CODES = ['agent_quota_exhausted', 'agent_auth_failed', 'agent_key_missing', 'agent_key_presence_required', 'agent_rate_limited', 'agent_context_full', 'agent_request_rejected', 'agent_image_unsupported', 'agent_service_unavailable', 'agent_network_error', 'agent_empty_response'] as const

export const DSR_PROVIDER_FAILURE_CODES = ['QUOTA', 'ACCOUNT_QUOTA', 'AUTH', 'INVALID_CREDENTIAL', 'MISSING_CREDENTIAL', 'RATE_LIMIT', 'CONTEXT_WINDOW_EXCEEDED', 'INVALID_REQUEST', 'UNSUPPORTED_CONTENT', 'SERVER', 'TIMEOUT', 'TRANSPORT', 'EMPTY_RESPONSE'] as const
