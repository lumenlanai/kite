package wire

const TypeSessionShells Type = "session.shells"
const CapSessionShellsV1 = "session.shells.v1"

type SessionShells struct {
	SessionID  string `json:"sessionId"`
	RunID      string `json:"runId,omitempty"`
	Generation string `json:"generation,omitempty"`
	Shells     int    `json:"shells"`
	At         int64  `json:"at"`
}
