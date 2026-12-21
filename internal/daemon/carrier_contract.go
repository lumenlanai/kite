package daemon

import (
	"context"
	"time"

	"github.com/lumenlanai/kite/wire"
)

// Carrier only translates commands and reports native facts. It cannot publish turn.done,
// choose a phase, cache capabilities or turn diagnostic prose into a reason code.
// CT freezes signatures only; no existing carrier implements this interface yet.
type Carrier interface {
	Vendor() string
	Probe(context.Context, ProbeRequest) ProbeReport
	Write(context.Context, AcceptedInput) error
	Interrupt() error
	Select(model, effort string) error
	Answer(waitID string, choice WaitAnswer) error
	Facts() <-chan Fact
}
type ProbeRequest struct {
	CheckID   string
	MachineID string
	Agent     string
	Items     []string // runtime, key_valid, balance, catalog; relay owns key_bound/key_exchange
}
type ProbeReport struct {
	Items   []wire.ReadinessItem
	Catalog *wire.ReadinessCatalog
}
type AcceptedInput struct {
	SessionID   string
	RunID       string
	Generation  string // fixed by relay or the arbiter before Write
	DeliveryID  string
	Text        string // already secret-filtered
	Attachments []wire.DeliverAttachment
}
type FactKind string

const (
	FactWritten         FactKind = "written"
	FactText            FactKind = "text"
	FactThought         FactKind = "thought"
	FactTool            FactKind = "tool"
	FactUsage           FactKind = "usage"
	FactWaitOpened      FactKind = "wait_opened"
	FactWaitClosed      FactKind = "wait_closed"
	FactTurnSucceeded   FactKind = "turn_succeeded"
	FactTurnInterrupted FactKind = "turn_interrupted"
	FactTurnFailed      FactKind = "turn_failed"
	FactModelSelected   FactKind = "model_selected"
	FactExited          FactKind = "exited"
)

type Fact struct {
	Code       string // normalized terminal reason; StopReason retains the native stop reason
	Kind       FactKind
	At         time.Time
	SessionID  string
	RunID      string
	Generation string
	Source     string // vendor | process | transport; metadata, not error classification
	Text       string
	Tool       *ToolFact
	Wait       *WaitFact
	Failure    *FailureFact
	Usage      *wire.Usage
	transport  wire.SessionTransport
	usageModel string // ACP：这一轮结束时会话的模型，只用于用量分桶
	Model      string
	Effort     string
	StopReason string // native successful stop reason, e.g. max_tokens/refusal
	Completion *TurnCompletionFact
	Exit       *ExitFact
}

// FailureFact has exactly the ACP v2 ErrorStopReason.error envelope.
// data.failure is the only recognized vendor-specific classification input.
// The transport adapter must filter diagnostic message/data before logging or emitting.
type FailureFact = wire.TurnFailure

type ToolFact struct {
	ID     string
	Name   string
	Kind   string
	Status string
	Text   string
}
type WaitFact struct {
	ID         string
	Kind       string // permission | question
	ToolCallID string
	Options    []WaitOption
	Multiple   bool
}
type WaitOption struct {
	ID    string
	Label string
}
type WaitAnswer struct {
	OptionIDs []string
	Text      string
}
type ExitFact struct {
	Code   int
	Signal string
}

// TurnArbiter is the single turn terminal writer. Observe returns true only when it
// accepts a candidate; duplicates return false and emit nothing. A session has one
// arbiter across runIds; callers must bind facts to a run and generation before Observe.
// TA chooses the concrete turnArbiter implementation, locking and frame sink.
type TurnArbiter interface {
	Begin(runID, generation string) error
	NativeGeneration(runID string) (string, error)
	Observe(Fact) bool
}

// TurnCompletionFact preserves existing completion metadata while TA changes the writer.
// It is a candidate payload, not permission for the carrier to emit a terminal frame.
type TurnCompletionFact struct {
	TotalCostUsd  float64
	ContextWindow int64
	ContextUsed   int64
	Background    []wire.BackgroundTask
	// WakeupPending：这一轮收尾时挂着定时唤醒。只补进上行的 turn.done 副本，排空与 shell 计数仍按 Background 原生清单。
	WakeupPending bool
	ModelStop     *wire.ModelStop
	// Model / Detail —— 结束原因需要指名模型时带出（codex 账号不支持该模型）。
	Model  string
	Detail string
}
