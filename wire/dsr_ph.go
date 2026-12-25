package wire

const TypeSessionPhase Type = "session.phase"

// SessionUpgradeDrain asks the current daemon to quiesce one idle process.
// It is sent only after the daemon advertises the matching capability.
const TypeSessionUpgradeDrain Type = "session.upgrade_drain"
const CapSessionUpgradeDrain = "session.upgrade_drain.v1"
const CapSessionUpgradeShutdown = "session.upgrade_shutdown.v1"

type SessionUpgradeDrain struct {
	SessionID string `json:"sessionId"`
	RunID     string `json:"runId"`
	Shutdown  bool   `json:"shutdown,omitempty"`
}

type SessionPhaseValue string

const (
	PhasePreparing   SessionPhaseValue = "preparing"
	PhaseReady       SessionPhaseValue = "ready"
	PhaseTurnRunning SessionPhaseValue = "turn_running"
	PhaseTurnFailed  SessionPhaseValue = "turn_failed"
	PhaseEnded       SessionPhaseValue = "ended"
)

// SessionPhase is emitted only by relay; RunID separates explicit resumes.
// Waiting is valid only in turn_running. Code is the end/failure code, never prose.
// TurnOpen is display only: the transcript has a turn in progress that relay did not open.
type SessionPhase struct {
	BackgroundShells int               `json:"backgroundShells,omitempty"`
	TurnOpen         bool              `json:"turnOpen,omitempty"`
	SessionID        string            `json:"sessionId"`
	RunID            string            `json:"runId"`
	Phase            SessionPhaseValue `json:"phase"`
	Waiting          bool              `json:"waiting"`
	Generation       string            `json:"generation,omitempty"`
	Code             string            `json:"code,omitempty"`
	Failure          *TurnFailure      `json:"failure,omitempty"`
	At               int64             `json:"at"`
}

// These predicates are contract definitions only; PH will wire them into lifecycle/drain.
func (p SessionPhaseValue) Running() bool {
	return p == PhasePreparing || p == PhaseReady || p == PhaseTurnRunning || p == PhaseTurnFailed
}
func (p SessionPhaseValue) BlocksDrain() bool {
	return p == PhasePreparing || p == PhaseTurnRunning
}
