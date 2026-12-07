package wire

const SSHServersPath = "/v1/ssh-servers"

type SSHServerScope struct {
	Kind   string `json:"kind"`
	TeamID string `json:"teamId,omitempty"`
	Label  string `json:"label"`
}

type SSHServerAccess struct {
	Manage   bool `json:"manage"`
	Terminal bool `json:"terminal"`
	Delegate bool `json:"delegate"`
}

type SSHCredentialView struct {
	Method    string `json:"method"`
	Rev       uint64 `json:"rev"`
	UpdatedAt int64  `json:"updatedAt"`
}

type SSHHostKeyView struct {
	State              string `json:"state"`
	Algorithm          string `json:"algorithm,omitempty"`
	Fingerprint        string `json:"fingerprint,omitempty"`
	PendingAlgorithm   string `json:"pendingAlgorithm,omitempty"`
	PendingFingerprint string `json:"pendingFingerprint,omitempty"`
}

type SSHServerView struct {
	ServerID   string             `json:"serverId"`
	Name       string             `json:"name"`
	Host       string             `json:"host"`
	Port       int                `json:"port"`
	Username   string             `json:"username"`
	AuthMethod string             `json:"authMethod"`
	Scope      SSHServerScope     `json:"scope"`
	State      string             `json:"state"`
	Credential *SSHCredentialView `json:"credential"`
	HostKey    SSHHostKeyView     `json:"hostKey"`
	Access     SSHServerAccess    `json:"access"`
	Version    uint64             `json:"version"`
	UpdatedAt  int64              `json:"updatedAt"`
}

type SSHServerList struct {
	Servers []SSHServerView `json:"servers"`
	Next    string          `json:"next,omitempty"`
}

type SSHServerCreateRequest struct {
	IdempotencyKey     string         `json:"idempotencyKey"`
	Name               string         `json:"name"`
	Host               string         `json:"host"`
	Port               int            `json:"port"`
	Username           string         `json:"username"`
	AuthMethod         string         `json:"authMethod"`
	Scope              SSHServerScope `json:"scope"`
	HostKeyFingerprint string         `json:"hostKeyFingerprint,omitempty"`
}

type SSHServerUpdateRequest struct {
	ExpectedVersion uint64  `json:"expectedVersion"`
	Name            *string `json:"name,omitempty"`
	Host            *string `json:"host,omitempty"`
	Port            *int    `json:"port,omitempty"`
	Username        *string `json:"username,omitempty"`
}

type SSHServerCredentialRequest struct {
	ExpectedVersion uint64 `json:"expectedVersion"`
	AuthMethod      string `json:"authMethod"`
	Password        string `json:"password,omitempty"`
	PrivateKey      string `json:"privateKey,omitempty"`
	Passphrase      string `json:"passphrase,omitempty"`
}

type SSHServerCredentialResponse struct {
	Credential SSHCredentialView `json:"credential"`
}

type SSHServerHostKeyRequest struct {
	ExpectedVersion uint64 `json:"expectedVersion"`
	Algorithm       string `json:"algorithm"`
	Fingerprint     string `json:"fingerprint"`
}

type SSHServerStateRequest struct {
	ExpectedVersion uint64 `json:"expectedVersion"`
	State           string `json:"state"`
}

type SSHServerUsagePage struct {
	Records []SSHServerUsageRecord `json:"records"`
	Next    string                 `json:"next,omitempty"`
}

type SSHServerUsageRecord struct {
	SessionID string `json:"sessionId"`
	StartedBy string `json:"startedBy"`
	Operator  string `json:"operator"`
	Via       string `json:"via"`
	StartedAt int64  `json:"startedAt"`
	EndedAt   *int64 `json:"endedAt"`
	EndCode   string `json:"endCode"`
}

type SSHServerGrant struct {
	TeamID   string `json:"teamId"`
	MemberID string `json:"memberId"`
	Terminal bool   `json:"terminal"`
	Delegate bool   `json:"delegate"`
}

type SSHServerGrantsRequest struct {
	ExpectedVersion uint64           `json:"expectedVersion"`
	Grants          []SSHServerGrant `json:"grants"`
}

type SSHServerGrantsResponse struct {
	Grants  []SSHServerGrant `json:"grants"`
	Version uint64           `json:"version"`
	Next    string           `json:"next,omitempty"`
}
