package wire

// TypeSessionWaits republishes the current open waits after a transport gap.
const TypeSessionWaits Type = "session.waits"

type SessionWaits struct {
	SessionID  string     `json:"sessionId"`
	Epoch      string     `json:"epoch"`
	Rev        int64      `json:"rev"`
	Items      []ConvItem `json:"items"`
	SnapshotID string     `json:"snapshotId,omitempty"`
	Part       int        `json:"part,omitempty"`
	Parts      int        `json:"parts,omitempty"`
}
