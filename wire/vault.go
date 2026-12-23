package wire

// The vault keeps what a member connects accounts with. No view here carries a
// stored value.

type VaultRef struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type VaultUse struct {
	InstallID string `json:"installId,omitempty"`
	Name      string `json:"name"`
}

type VaultItem struct {
	ID         string         `json:"id"`
	Name       string         `json:"name"`
	Kind       string         `json:"kind"` // secret | login | plugin_secret | agent_key
	Site       LocalText      `json:"site"`
	Type       LocalText      `json:"type"`
	Status     string         `json:"status"` // ok | expiring | expired | rejected
	ExpiresAt  string         `json:"expiresAt,omitempty"`
	UsedBy     []VaultUse     `json:"usedBy"`
	Fields     []OpsCredField `json:"fields,omitempty"`  // asked for when replacing
	Actions    []string       `json:"actions"`           // replace | delete | reconnect | disconnect | stop
	Checked    bool           `json:"checked,omitempty"` // tried before a replacement is saved
	Generation int64          `json:"generation"`
}

type VaultType struct {
	Key    string         `json:"key"`
	Site   LocalText      `json:"site"`
	Type   LocalText      `json:"type"`
	Fields []OpsCredField `json:"fields"`
}

type VaultPage struct {
	Items     []VaultItem `json:"items"`
	Total     int         `json:"total"`
	NeedCount int         `json:"needCount"`
	Next      string      `json:"next,omitempty"`
	Types     []VaultType `json:"types"`
}
