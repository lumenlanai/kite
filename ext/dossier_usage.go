package ext

// DossierUsage tracks the active versions in a session's dossier.
type DossierUsage struct {
	UsedBytes        int64  `json:"usedBytes"`
	LimitBytes       int64  `json:"limitBytes"`
	MaxLimitBytes    int64  `json:"maxLimitBytes"`
	TrashBytes       int64  `json:"trashBytes"`
	EssentialBytes   int64  `json:"essentialBytes"`
	State            string `json:"state"`
	NextLimitBytes   int64  `json:"nextLimitBytes,omitempty"`
	ExpandDecisionID string `json:"expandDecisionId,omitempty"`
}

type DossierLargeFile struct {
	Path     string `json:"path"`
	Bytes    int64  `json:"bytes"`
	Versions int    `json:"versions"`
}

// DossierExpandAsk is the persisted context of a dossier_expand decision.
type DossierExpandAsk struct {
	ActionID       string             `json:"actionId"`
	Codename       string             `json:"codename"`
	UsedBytes      int64              `json:"usedBytes"`
	LimitBytes     int64              `json:"limitBytes"`
	NextLimitBytes int64              `json:"nextLimitBytes"`
	Round          int                `json:"round"`
	Largest        []DossierLargeFile `json:"largest"`
	MoreFiles      int                `json:"moreFiles"`
	Reason         string             `json:"reason,omitempty"`
}
