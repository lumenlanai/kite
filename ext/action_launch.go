package ext

import (
	"encoding/json"
	"time"
)

type ActionLaunchSpec struct {
	Tier      string `json:"tier,omitempty"`
	MachineID string `json:"machineId,omitempty"`
	Workspace string `json:"workspace,omitempty"`
	Agent     string `json:"agent,omitempty"`
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
}

// StartExitedError describes a session that exited before the action could start.
type StartExitedError struct {
	MachineID string
	Machine   string
	Agent     string
	Code      string
}

func (e StartExitedError) Error() string { return "start_session_exited" }

type ActionRef struct {
	Rev       uint64    `json:"rev"`
	TaskID    string    `json:"-"`
	Owner     string    `json:"-"`
	Kind      string    `json:"kind"`
	Ref       string    `json:"ref"`
	Label     string    `json:"label,omitempty"`
	Pin       string    `json:"pin,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

type CreateDraftInput struct {
	TaskID            string
	LaunchRequestHash string
	LaunchPending     bool
	Codename          string
	Brief             string
	Goal              string
	Launch            *ActionLaunchSpec
	Refs              []ActionRef
	LaunchClient      string
}

// ActionHeadView is the identity of a newly created draft.
type ActionHeadView struct {
	ID       string `json:"id"`
	Codename string `json:"codename"`
}

type ActionStartPlan struct {
	Mode            string            `json:"mode"`
	MachineName     string            `json:"machineName,omitempty"`
	Params          ActionLaunchSpec  `json:"params"`
	SlotsRequired   int               `json:"concurrentSlotsRequired"`
	ExecutionParams ActionStartParams `json:"-"`
}

// AgentStartPreview projects the fields used by edition action and device tools.
type AgentStartPreview struct {
	Credential    string
	Tool          string
	Expires       time.Time
	RetainUntil   *time.Time
	ActionDossier *ActionDossierPreview
	AppReplay     *AppLaunchReplay
	Desktop       json.RawMessage
	Result        json.RawMessage
}
