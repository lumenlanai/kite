package ext

import "time"

type ShareStatus string

const (
	ShareStatusPending ShareStatus = "pending"
	ShareStatusActive  ShareStatus = "active"
)

// ShareGrant is the authorization record returned by the edition's share view.
type ShareGrant struct {
	ID             string       `json:"id"`
	MachineID      string       `json:"machineId"`
	SharerAccount  string       `json:"sharerAccount"`
	SharerPhone    string       `json:"sharerPhone"`
	GranteePhone   string       `json:"granteePhone"`
	GranteeAccount string       `json:"granteeAccount"`
	Scope          MachineScope `json:"scope"`
	Status         ShareStatus  `json:"status"`
	ExpiresAt      *time.Time   `json:"expiresAt,omitempty"`
	CreatedAt      time.Time    `json:"createdAt"`
	AcceptedAt     *time.Time   `json:"acceptedAt,omitempty"`
	Revoked        bool         `json:"revoked"`
}
