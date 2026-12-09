package wire

import "regexp"

const (
	TypeAdminRunPrepare  Type = "admin.run.prepare"
	TypeAdminRunPrepared Type = "admin.run.prepared"
	TypeAdminRunStart    Type = "admin.run.start"
	TypeAdminRunState    Type = "admin.run.state"
	TypeAdminRunCancel   Type = "admin.run.cancel"
	TypeAdminOpen        Type = "admin.open"
	TypeAdminOpenResult  Type = "admin.open.result"
	TypeAdminClose       Type = "admin.close"
	TypeAdminInput       Type = "admin.input"
	TypeAdminResize      Type = "admin.resize"
	TypeAdminOutput      Type = "admin.output"
	TypeAdminAttach      Type = "admin.attach"
	TypeAdminDetached    Type = "admin.detached"

	CapAdminRun = "admin.run.v1"
)

var adminRunIDPattern = regexp.MustCompile(`^adm_[A-Za-z0-9_-]{22}$`)

func ValidAdminRunID(runID string) bool { return adminRunIDPattern.MatchString(runID) }

type AdminRunStateName string

const (
	AdminRunPreparing        AdminRunStateName = "preparing"
	AdminRunTrial            AdminRunStateName = "trial"
	AdminRunNeedsPassword    AdminRunStateName = "needs_password"
	AdminRunRequested        AdminRunStateName = "requested"
	AdminRunAwaitingPassword AdminRunStateName = "awaiting_password"
	AdminRunRunning          AdminRunStateName = "running"
	AdminRunSucceeded        AdminRunStateName = "succeeded"
	AdminRunFailed           AdminRunStateName = "failed"
	AdminRunAuthFailed       AdminRunStateName = "auth_failed"
	AdminRunTimeout          AdminRunStateName = "timeout"
	AdminRunCancelled        AdminRunStateName = "cancelled"
	AdminRunMachineOffline   AdminRunStateName = "machine_offline"
	AdminRunDaemonRestarted  AdminRunStateName = "daemon_restarted"
	AdminRunExpired          AdminRunStateName = "expired"
	AdminRunStale            AdminRunStateName = "stale"
)

func (s AdminRunStateName) IsTerminal() bool {
	switch s {
	case AdminRunSucceeded, AdminRunFailed, AdminRunAuthFailed, AdminRunTimeout, AdminRunCancelled,
		AdminRunMachineOffline, AdminRunDaemonRestarted, AdminRunExpired, AdminRunStale:
		return true
	default:
		return false
	}
}

type AdminRunRequest struct {
	Kind     string            `json:"kind"`
	Template string            `json:"template,omitempty"`
	Args     map[string]string `json:"args,omitempty"`
	Argv     []string          `json:"argv,omitempty"`
}

type AdminRunPrepare struct {
	RunID     string          `json:"runId"`
	Request   AdminRunRequest `json:"request"`
	Initiator string          `json:"initiator"`
	Locale    string          `json:"locale"`
}

type AdminRunDisplay struct {
	Summary map[string]string `json:"summary"`
	Command string            `json:"command"`
	Full    string            `json:"full"`
	Lines   []string          `json:"lines"`
}

type AdminRunPrepared struct {
	RunID           string          `json:"runId"`
	Display         AdminRunDisplay `json:"display"`
	Fingerprint     string          `json:"fingerprint"`
	TimeoutSeconds  int             `json:"timeoutSeconds"`
	NoPasswordTrial bool            `json:"noPasswordTrial"`
}

type AdminRunStart struct {
	RunID       string          `json:"runId"`
	Mode        string          `json:"mode"`
	Request     AdminRunRequest `json:"request"`
	Fingerprint string          `json:"fingerprint"`
	Cols        int             `json:"cols"`
	Rows        int             `json:"rows"`
	Locale      string          `json:"locale"`
}

type AdminRunState struct {
	RunID         string            `json:"runId"`
	State         AdminRunStateName `json:"state"`
	Phase         string            `json:"phase,omitempty"`
	Reason        string            `json:"reason,omitempty"`
	ExitCode      *int              `json:"exitCode,omitempty"`
	ExitConfirmed *bool             `json:"exitConfirmed,omitempty"`
	OutputTail    string            `json:"outputTail,omitempty"`
	BootID        string            `json:"bootId"`
	Resync        bool              `json:"resync,omitempty"`
	Target        string            `json:"target,omitempty"`
}

type AdminRunCancel struct {
	RunID  string `json:"runId"`
	Reason string `json:"reason"`
}

type AdminOpen struct {
	RequestID string `json:"requestId"`
	RunID     string `json:"runId"`
	Cols      int    `json:"cols"`
	Rows      int    `json:"rows"`
}

type AdminOpenResult struct {
	RequestID string `json:"requestId"`
	RunID     string `json:"runId"`
	OK        bool   `json:"ok"`
	Code      string `json:"code,omitempty"`
}

type AdminClose struct {
	RunID string `json:"runId"`
}

// AdminInput contains sensitive keystrokes. Forward it only on the dedicated
// administrator terminal path without retaining or logging the payload.
type AdminInput struct {
	RunID   string `json:"runId"`
	DataB64 string `json:"data"`
}

type AdminResize struct {
	RunID string `json:"runId"`
	Cols  int    `json:"cols"`
	Rows  int    `json:"rows"`
}

type AdminOutput struct {
	RunID   string `json:"runId"`
	Seq     int64  `json:"seq"`
	DataB64 string `json:"data"`
	Reset   bool   `json:"reset,omitempty"`
}

type AdminAttach struct {
	RunID string `json:"runId"`
}

type AdminDetached struct {
	RunID string `json:"runId"`
}

type AdminRunAvailability struct {
	Available bool                `json:"available"`
	Reason    string              `json:"reason,omitempty"`
	Templates []AdminTemplateInfo `json:"templates"`
	Commands  bool                `json:"commands,omitempty"`
}

type AdminTemplateInfo struct {
	Name    string               `json:"name"`
	Summary map[string]string    `json:"summary"`
	Params  []AdminTemplateParam `json:"params"`
}

type AdminTemplateParam struct {
	Name   string   `json:"name"`
	Values []string `json:"values"`
}
