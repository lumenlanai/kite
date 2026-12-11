package ext

import (
	"time"

	"github.com/lumenlanai/kite/wire"
)

// SessionTitleInput holds the title and action-lane information captured in a session snapshot.
type SessionTitleInput struct {
	Title       string
	TitleSource string
	TaskID      string
	TaskLane    string
}

// SessionPendingIndex is the set of session IDs with pending approvals and reviews visible to an owner.
type SessionPendingIndex struct {
	Approvals map[string]bool
	Reviews   map[string]bool
}

// SessionToolView is the portion of the session tool view needed by the desktop plugin.
type SessionToolView struct {
	MachineName string
	Waiting     *SessionWaiting
}

type SessionWaiting struct {
	Reason  string
	BatchID string
	MenuID  string
}

// SessionEventSource carries the session facts used when recording an agent event.
type SessionEventSource struct {
	SessionTitleInput
	ID                     string
	MachineID              string
	TaskRole               string
	Goal                   string
	Vendor                 string
	TUI                    bool
	DispatchedBySession    string
	DispatchedByCredential string
}

// RemovedTaskSession carries the state needed to preserve an action member's history after removal.
type RemovedTaskSession struct {
	SessionTitleInput
	ID         string
	TaskRole   string
	MachineID  string
	Agent      string
	Workspace  string
	Goal       string
	Code       string
	StartedAt  time.Time
	EndedAt    *time.Time
	LastNotice *SessionNotice
}

// Session is the snapshot shared with edition services for secret delivery and team actions.
type Session struct {
	SessionEventSource
	Agent      string
	Workspace  string
	Kind       string
	StartedBy  string
	StartedAt  time.Time
	EndedAt    *time.Time
	ActionRole wire.ActionRole
	Running    bool
	Attended   bool
	// SecretEligible 是 daemon 对这个会话的「可以接受密钥交付」结论（wire.SessionStarted.SecretEligible）。
	// 旧 daemon 不报时为 false；配合 DaemonSupportsSecretEligible 才分得清「旧 daemon 没说」与「新 daemon 说不可以」。
	SecretEligible bool
	SecretReason   string
	PermissionMode string
	// PermissionSwitch 只在换模式还没有结论时出现（relay 热状态）。
	PermissionSwitch *wire.SessionPermissionSwitch
	TeamNorms        []SessionNormRef
}

type SessionNormRef struct {
	ID      string
	Version uint64
}

type PermissionSwitchSecretNameKey struct{}

type SessionReader interface {
	GetSession(sessionID string) (Session, bool)
	ListSessions() []Session
	ListMachineSessions(machineID string) []Session
}
