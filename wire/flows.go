package wire

import "encoding/json"

// Release flows and test environments: the shapes shared by the relay, the web
// client and agents. web/src/wire/flows.ts mirrors this file field by field.

// TypeFlowRun announces that a run changed. It carries no content: the reader
// fetches the run again, and catches up by rev after a reconnect.
const TypeFlowRun Type = "flow.run"

type FlowRunEvent struct {
	RunID  string `json:"runId"`
	Rev    int64  `json:"rev"`
	State  string `json:"state"`
	StepID string `json:"stepId,omitempty"`
	// Installs are the installed applications that may see this run. The web
	// client passes the signal on to these only.
	Installs []string `json:"installs,omitempty"`
	// Missed stands alone: a change could not be told, so fetch again.
	Missed bool `json:"missed,omitempty"`
}

// Purpose of a flow.
const (
	FlowKindRelease     = "release"
	FlowKindEnvironment = "environment"
)

// Kind of a step.
const (
	FlowStepTool    = "tool"
	FlowStepEntry   = "entry"
	FlowStepCheck   = "check"
	FlowStepHold    = "hold"
	FlowStepConfirm = "confirm"
)

// The three step lists of a definition.
const (
	FlowGroupSteps  = "steps"
	FlowGroupUndo   = "undo"
	FlowGroupAlways = "always"
)

// State of a run.
const (
	FlowRunAwaitingApproval = "awaiting_approval"
	FlowRunRunning          = "running"
	FlowRunPaused           = "paused"
	FlowRunFinishing        = "finishing"
	FlowRunSucceeded        = "succeeded"
	FlowRunFailed           = "failed"
	FlowRunUndone           = "undone"
	FlowRunStopped          = "stopped"
	FlowRunRejected         = "rejected"
	FlowRunExpired          = "expired"
	FlowRunStale            = "stale"
	FlowRunCleanupFailed    = "cleanup_failed"
)

// State of a step.
const (
	FlowStepPending = "pending"
	FlowStepRunning = "running"
	FlowStepDone    = "done"
	FlowStepFailed  = "failed"
	FlowStepUnknown = "unknown"
	FlowStepSkipped = "skipped"
)

// Why a run or a step stopped moving.
const (
	FlowReasonStepFailed        = "step_failed"
	FlowReasonStepTimedOut      = "step_timed_out"
	FlowReasonCheckMismatch     = "check_mismatch"
	FlowReasonResultUnknown     = "result_unknown"
	FlowReasonOverBudget        = "over_budget"
	FlowReasonPriceUnknown      = "price_unknown"
	FlowReasonPluginChanged     = "plugin_changed"
	FlowReasonDependencyBlocked = "dependency_blocked"
	FlowReasonTargetNotOwned    = "target_not_owned"
	FlowReasonPolicyDenied      = "policy_denied"
	FlowReasonMachineOffline    = "machine_offline"
	FlowReasonScriptMismatch    = "script_mismatch"
	FlowReasonResourceLost      = "resource_lost"
	FlowReasonNeedsPerson       = "needs_person"
	FlowReasonByUser            = "by_user"
	FlowReasonByAgent           = "by_agent"
	// The two below occur only while a run is finishing: the vendor cannot be
	// read to confirm a server is off, or it is still on after its release time.
	FlowReasonVendorUnreachable = "vendor_unreachable"
	FlowReasonReleaseOverdue    = "release_overdue"
)

// Control actions. FlowRun.Actions lists those the reader may take now.
const (
	FlowActionPause       = "pause"
	FlowActionResume      = "resume"
	FlowActionStop        = "stop"
	FlowActionRetry       = "retry"
	FlowActionEndHold     = "end_hold"
	FlowActionRequestUndo = "request_undo"
	// Only the user, on the web, may take the ones below.
	FlowActionApplied        = "applied"
	FlowActionNotApplied     = "not_applied"
	FlowActionHandled        = "handled"
	FlowActionConsoleChecked = "console_checked"
)

// State of a grant that lets agents start a flow on their own.
const (
	FlowGrantActive  = "active"
	FlowGrantChanged = "changed"
	FlowGrantUsedUp  = "used_up"
	FlowGrantExpired = "expired"
	FlowGrantRevoked = "revoked"
)

// Error codes of the flow endpoints.
const (
	FlowErrInvalid          = "flow_invalid"
	FlowErrVersionConflict  = "flow_version_conflict"
	FlowErrPlanStale        = "flow_plan_stale"
	FlowErrBlocked          = "flow_blocked"
	FlowErrRunActive        = "flow_run_active"
	FlowErrRunEnded         = "flow_run_ended"
	FlowErrRevConflict      = "flow_rev_conflict"
	FlowErrActionNotAllowed = "flow_action_not_allowed"
	FlowErrUserOnly         = "flow_user_only"
	FlowErrGrantUnavailable = "flow_grant_unavailable"
	FlowErrNotFound         = "flow_not_found"
	FlowErrUnavailable      = "flow_unavailable"
)

// ── Definition (schema 1) ──

// FlowDefinition is what a version of a flow runs. A value may be a literal,
// {"$input": id}, {"$from": "step.path"} or {"$join": [...]}.
type FlowDefinition struct {
	Schema    int             `json:"schema"`
	Product   FlowProduct     `json:"product"`
	Kind      string          `json:"kind"`
	Inputs    []FlowInput     `json:"inputs"`
	Limits    FlowLimits      `json:"limits"`
	Preflight []FlowPreflight `json:"preflight,omitempty"`
	Steps     []FlowStep      `json:"steps"`
	Undo      []FlowStep      `json:"undo"`
	Always    []FlowStep      `json:"always"`
}

type FlowProduct struct {
	ID   string `json:"id"`
	Name string `json:"name"`
}

type FlowInput struct {
	ID      string    `json:"id"`
	Label   LocalText `json:"label"`
	Role    string    `json:"role,omitempty"`
	Pattern string    `json:"pattern,omitempty"`
}

type FlowLimits struct {
	Cost    Money `json:"cost"`
	Minutes int   `json:"minutes"`
}

type FlowPreflight struct {
	ID    string    `json:"id"`
	Label LocalText `json:"label"`
	Check FlowCheck `json:"check"`
}

type FlowStep struct {
	ID         string     `json:"id"`
	Label      LocalText  `json:"label"`
	Kind       string     `json:"kind"`
	Tool       *FlowTool  `json:"tool,omitempty"`
	Entry      *FlowEntry `json:"entry,omitempty"`
	Check      *FlowCheck `json:"check,omitempty"`
	Hold       *FlowHold  `json:"hold,omitempty"`
	TimeoutSec int        `json:"timeoutSec"`
	Retry      int        `json:"retry,omitempty"`
	OnFail     string     `json:"onFail,omitempty"` // pause (default) | undo | finish
}

type FlowTool struct {
	Plugin     string          `json:"plugin"`
	Name       string          `json:"name"`
	Args       json.RawMessage `json:"args,omitempty"`
	Cap        *Money          `json:"cap,omitempty"`
	MaxMinutes int             `json:"maxMinutes,omitempty"`
	Deletes    *FlowDeletes    `json:"deletes,omitempty"`
}

type FlowDeletes struct {
	Kinds []string `json:"kinds"`
	Max   int      `json:"max"`
}

type FlowEntry struct {
	Machine string          `json:"machine"`
	Entry   string          `json:"entry"`
	Mode    string          `json:"mode,omitempty"`
	Args    json.RawMessage `json:"args,omitempty"`
	Script  FlowScript      `json:"script"`
}

type FlowScript struct {
	Path   string `json:"path"`
	Commit string `json:"commit"`
	SHA256 string `json:"sha256"`
}

// FlowCheck reads either a tool or a public https URL.
type FlowCheck struct {
	Tool     *FlowTool       `json:"tool,omitempty"`
	URL      string          `json:"url,omitempty"`
	Path     string          `json:"path"`
	Equals   json.RawMessage `json:"equals"`
	EverySec int             `json:"everySec,omitempty"`
	FailOn   *FlowFailOn     `json:"failOn,omitempty"`
}

type FlowFailOn struct {
	Path string            `json:"path"`
	In   []json.RawMessage `json:"in"`
}

type FlowHold struct {
	MaxMinutes int        `json:"maxMinutes"`
	While      *FlowCheck `json:"while,omitempty"`
	// Address is what a test environment hands out while it is open: a literal,
	// $input or $join that makes a public https address.
	Address json.RawMessage `json:"address,omitempty"`
}

// ── Views ──

type Flow struct {
	FlowID    string          `json:"flowId"`
	App       string          `json:"app"`
	Product   FlowProduct     `json:"product"`
	Kind      string          `json:"kind"`
	Name      string          `json:"name"`
	Version   int             `json:"version"`
	UpdatedAt string          `json:"updatedAt"`
	LastRun   *FlowRunSummary `json:"lastRun,omitempty"`
}

type FlowVersion struct {
	FlowID     string         `json:"flowId"`
	Version    int            `json:"version"`
	Digest     string         `json:"digest"`
	Note       string         `json:"note"`
	Author     OpsActor       `json:"author"`
	CreatedAt  string         `json:"createdAt"`
	Definition FlowDefinition `json:"definition"`
	Problems   []FlowProblem  `json:"problems,omitempty"`
}

type FlowProblem struct {
	StepID string `json:"stepId"`
	Field  string `json:"field"`
	Code   string `json:"code"`
}

type FlowDiff struct {
	Against int              `json:"against"`
	Steps   []FlowStepDiff   `json:"steps"`
	Scripts []FlowScriptDiff `json:"scripts"`
}

type FlowStepDiff struct {
	StepID string    `json:"stepId"`
	Label  LocalText `json:"label"`
	Change string    `json:"change"` // added | removed | changed
	Lines  []string  `json:"lines"`
}

type FlowScriptDiff struct {
	Path  string `json:"path"`
	Patch string `json:"patch"`
}

// FlowPlan is what a confirmation freezes. Blockers keeps a run from being asked for.
type FlowPlan struct {
	PlanDigest     string            `json:"planDigest"`
	FlowID         string            `json:"flowId"`
	Version        int               `json:"version"`
	Inputs         map[string]string `json:"inputs"`
	Asks           []FlowAsk         `json:"asks"`
	Steps          []FlowPlanStep    `json:"steps"`
	Cap            FlowCap           `json:"cap"`
	Keeps          []LocalText       `json:"keeps"`
	Diff           *FlowDiff         `json:"diff,omitempty"`
	Blockers       []FlowBlocker     `json:"blockers"`
	ReleasedBefore bool              `json:"releasedBefore"`
	GrantMatched   bool              `json:"grantMatched"`
}

type FlowPlanStep struct {
	StepID string    `json:"stepId"`
	Label  LocalText `json:"label"`
	Kind   string    `json:"kind"`
	Risk   string    `json:"risk"`
}

type FlowCap struct {
	Total        Money     `json:"total"`
	Compute      Money     `json:"compute"`
	Disk         Money     `json:"disk"`
	Traffic      Money     `json:"traffic"`
	MaxMinutes   int       `json:"maxMinutes"`
	TrafficBasis LocalText `json:"trafficBasis"`
}

type FlowBlocker struct {
	StepID string           `json:"stepId,omitempty"`
	Code   string           `json:"code"`
	Reason LocalText        `json:"reason"`
	Next   *FlowBlockerNext `json:"next,omitempty"`
}

type FlowBlockerNext struct {
	Kind   string            `json:"kind"`
	Params map[string]string `json:"params,omitempty"`
}

type FlowAsk struct {
	StepID      string      `json:"stepId"`
	Label       LocalText   `json:"label"`
	Risk        string      `json:"risk"`
	ServiceName string      `json:"serviceName"`
	Preview     *OpsPreview `json:"preview,omitempty"`
	Cap         *Money      `json:"cap,omitempty"`
	Target      string      `json:"target,omitempty"`
	Separate    bool        `json:"separate"`

	// Deletes is the most a delete step may remove, and of which kinds.
	Deletes *FlowDeletes `json:"deletes,omitempty"`
}

type FlowRunSummary struct {
	RunID        string      `json:"runId"`
	FlowID       string      `json:"flowId"`
	App          string      `json:"app"`
	Product      FlowProduct `json:"product"`
	Kind         string      `json:"kind"`
	VersionLabel string      `json:"versionLabel"`
	State        string      `json:"state"`
	Code         string      `json:"code,omitempty"`
	Rev          int64       `json:"rev"`
	StartedAt    string      `json:"startedAt,omitempty"`
	FinishedAt   string      `json:"finishedAt,omitempty"`
	// By is who asked for the run.
	By OpsActor `json:"by"`
	// Ready says a test environment is open and can be used.
	Ready bool `json:"ready"`
	// Current is set while the run has not ended.
	Current *FlowRunCurrent `json:"current,omitempty"`
}

// FlowRunCurrent is where an unended run stands: the step it is at, step Index
// of Total, and what the reader may do with the run now.
type FlowRunCurrent struct {
	StepID    string     `json:"stepId"`
	Label     LocalText  `json:"label"`
	Kind      string     `json:"kind"`
	State     string     `json:"state"`
	Code      string     `json:"code,omitempty"`
	Reason    *LocalText `json:"reason,omitempty"`
	Next      *LocalText `json:"next,omitempty"`
	Index     int        `json:"index"`
	Total     int        `json:"total"`
	Actions   []string   `json:"actions"`
	NeedsUser bool       `json:"needsUser"` // the user can do something on the web that the reader cannot
	ReleaseAt string     `json:"releaseAt,omitempty"`
	Address   string     `json:"address,omitempty"`
}

type FlowRun struct {
	FlowRunSummary
	Plan          *FlowPlan      `json:"plan,omitempty"` // only when asked for
	Steps         []FlowStepView `json:"steps"`
	Outcome       string         `json:"outcome,omitempty"`
	SpentEstimate Money          `json:"spentEstimate"`
	Deadline      string         `json:"deadline,omitempty"`
	ReleaseAt     string         `json:"releaseAt,omitempty"`
	Address       string         `json:"address,omitempty"`
	EventsNext    int64          `json:"eventsNext"`
	NotifySession string         `json:"notifySession,omitempty"`
	DecisionID    string         `json:"decisionId,omitempty"`
	Actions       []string       `json:"actions"`
	NeedsUser     bool           `json:"needsUser"` // as in FlowRunCurrent
}

type FlowStepView struct {
	StepID     string     `json:"stepId"`
	Label      LocalText  `json:"label"`
	Kind       string     `json:"kind"`
	State      string     `json:"state"`
	Code       string     `json:"code,omitempty"`
	Reason     *LocalText `json:"reason,omitempty"`
	Next       *LocalText `json:"next,omitempty"`
	Attempt    int        `json:"attempt"`
	StartedAt  string     `json:"startedAt,omitempty"`
	FinishedAt string     `json:"finishedAt,omitempty"`
	CallID     string     `json:"callId,omitempty"`
	Tail       string     `json:"tail,omitempty"`
}

type FlowEvent struct {
	Seq    int64  `json:"seq"`
	At     string `json:"at"`
	StepID string `json:"stepId"`
	Level  string `json:"level"`
	Text   string `json:"text"`
}

type FlowGrant struct {
	GrantID     string `json:"grantId"`
	FlowID      string `json:"flowId"`
	FlowVersion int    `json:"flowVersion"`
	BaseRunID   string `json:"baseRunId"`
	Versions    string `json:"versions"`
	MaxRuns     int    `json:"maxRuns"`
	UsedRuns    int    `json:"usedRuns"`
	Cap         Money  `json:"cap"`
	ExpiresAt   string `json:"expiresAt"`
	State       string `json:"state"`
}

// ── Cards ──

// A card of a run is a decision of kind "flow_run"; its context is one of these,
// told apart by action. Only POST /v1/flow-runs/:id/decide answers it, with the
// digest the card carries.
const (
	FlowCardRun     = "run"
	FlowCardConfirm = "confirm"
)

// FlowRunCard asks the user to confirm a run. Cap.Total is the most the run can
// spend; the other amounts are the estimate it was worked out from, and traffic
// is billed on top of the server's own price. Steps lists every step that
// spends or changes something.
type FlowRunCard struct {
	Action       string         `json:"action"`
	RunID        string         `json:"runId"`
	PlanDigest   string         `json:"planDigest"`
	Product      FlowProduct    `json:"product"`
	Kind         string         `json:"kind"`
	VersionLabel string         `json:"versionLabel"`
	Cap          FlowCap        `json:"cap"`
	Steps        []FlowCardStep `json:"steps"`
	// Deletes is the most the run may remove, and of which kinds.
	Deletes *FlowDeletes `json:"deletes,omitempty"`
	// Machines are the computers that run a script.
	Machines []string `json:"machines"`
	// Changes counts the steps and scripts that differ from the version that
	// last succeeded; absent when none has.
	Changes        *int   `json:"changes,omitempty"`
	ReleasedBefore bool   `json:"releasedBefore"`
	ExpiresAt      string `json:"expiresAt"`
}

type FlowCardStep struct {
	StepID      string       `json:"stepId"`
	Group       string       `json:"group"`
	Label       LocalText    `json:"label"`
	Kind        string       `json:"kind"`
	Risk        string       `json:"risk"`
	ServiceName string       `json:"serviceName"`
	Target      string       `json:"target,omitempty"`
	Cap         *Money       `json:"cap,omitempty"`
	Deletes     *FlowDeletes `json:"deletes,omitempty"`
	Separate    bool         `json:"separate"`
}

// FlowConfirmCard holds a running run at a confirm step: confirm goes on,
// reject stops the run.
type FlowConfirmCard struct {
	Action       string      `json:"action"`
	RunID        string      `json:"runId"`
	PlanDigest   string      `json:"planDigest"`
	Product      FlowProduct `json:"product"`
	Kind         string      `json:"kind"`
	VersionLabel string      `json:"versionLabel"`
	StepID       string      `json:"stepId"`
	Label        LocalText   `json:"label"`
	ExpiresAt    string      `json:"expiresAt"`
}

// ── Lists ──

type FlowPage struct {
	Flows []Flow `json:"flows"`
	Next  string `json:"next,omitempty"`
}

type FlowDetail struct {
	Flow    Flow        `json:"flow"`
	Current FlowVersion `json:"current"`
	Diff    *FlowDiff   `json:"diff,omitempty"`
}

type FlowRunPage struct {
	Runs []FlowRunSummary `json:"runs"`
	Next string           `json:"next,omitempty"`
}

// FlowEventPage is a stretch of a run's log, oldest first. Next is what to pass
// as after to read on. More says there is more in the direction read: newer
// lines when reading after a line, older lines otherwise.
type FlowEventPage struct {
	Events []FlowEvent `json:"events"`
	Next   int64       `json:"next"`
	More   bool        `json:"more"`
}

type FlowGrantList struct {
	Grants []FlowGrant `json:"grants"`
}

// ── Requests ──

// SaveFlow stores a new version. FlowID and BaseVersion are empty for a new flow.
type SaveFlow struct {
	FlowID      string            `json:"flowId,omitempty"`
	BaseVersion int               `json:"baseVersion,omitempty"`
	App         string            `json:"app"`
	Name        string            `json:"name"`
	Note        string            `json:"note"`
	Definition  FlowDefinition    `json:"definition"`
	Scripts     map[string]string `json:"scripts,omitempty"`
}

type RunInput struct {
	FlowID  string            `json:"flowId"`
	Version int               `json:"version,omitempty"`
	Inputs  map[string]string `json:"inputs"`
}

type RequestRun struct {
	FlowID         string            `json:"flowId"`
	Version        int               `json:"version"`
	Inputs         map[string]string `json:"inputs"`
	PlanDigest     string            `json:"planDigest"`
	IdempotencyKey string            `json:"idempotencyKey"`
	NotifySession  string            `json:"notifySession,omitempty"`
}

type FlowDecision struct {
	PlanDigest string `json:"planDigest"`
	Approve    bool   `json:"approve"`
}

type FlowControl struct {
	Action      string `json:"action"`
	ExpectedRev int64  `json:"expectedRev"`
}

type FlowGrantRequest struct {
	RunID    string `json:"runId"`
	Versions string `json:"versions"`
	MaxRuns  int    `json:"maxRuns"`
	Cap      Money  `json:"cap"`
	Days     int    `json:"days"`
}

// FlowErrorResponse is the body of a failed flow request.
type FlowErrorResponse struct {
	Code        string          `json:"code"`
	Problems    []FlowProblem   `json:"problems,omitempty"`
	Version     *int            `json:"version,omitempty"` // a pointer so that 0 is still sent
	Changed     []string        `json:"changed,omitempty"`
	Blockers    []FlowBlocker   `json:"blockers,omitempty"`
	Run         *FlowRunSummary `json:"run,omitempty"`
	State       string          `json:"state,omitempty"`
	Rev         *int64          `json:"rev,omitempty"`
	Actions     []string        `json:"actions,omitempty"`
	ServiceName string          `json:"serviceName,omitempty"`
	Reason      string          `json:"reason,omitempty"`
}
