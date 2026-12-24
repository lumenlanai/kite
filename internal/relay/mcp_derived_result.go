package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

// These reasons are an allowlist, not a global classification by error string.
// Only audited pre-effect return sites may mint an unwrittenToolError. The same
// code after a partial write (or from an unaudited tool) remains replayable.
var derivedNoEffectReasons = map[string]string{
	"not_found":                  "target/ownership lookup rejected before any operation",
	"machine.offline":            "start/resume online preflight before reservations or preparation",
	"session_unavailable":        "running/online guard rejected before input or dispatch",
	"execution_denied":           "execution/input permission guard rejected before operation",
	"scope_denied":               "tool permission rejected before execution; restart denial audit may repeat under sampling",
	"user_review_required":       "agent cannot answer a user review; rejected before handler dispatch",
	"not_dispatcher":             "member-control permission rejected before input or staged mutation",
	"agent_unavailable":          "installed-agent check rejected before dispatch state is created",
	"invalid_text":               "text validation rejected before input or dispatch state is created",
	"native_input_requires_user": "session kind rejected before interaction resolution",
	"interaction_not_pending":    "pending interaction lookup rejected before resolution",
	"invalid_decision":           "permission decision validation rejected before resolution",
	"answer_required":            "review answer validation rejected before resolution",
	"unsupported_interaction":    "interaction kind validation rejected before resolution",
	"invalid_arguments":          "staged operation shape rejected before stagedDo",
	"session_start_rate_limited": "existing journal no-dispatch admission rejection",
	"action_concurrency_full":    "existing journal no-dispatch admission rejection",
	"submit_busy":                "existing journal no-write admission rejection",
	"submit_queue_full":          "existing journal no-write admission rejection",
	"draft_in_input":             "existing journal no-write draft protection",
	"delivery_unsupported":       "existing journal no-write capability rejection",
	"delivery_queue_full":        "existing journal no-write queue admission rejection",
	// 换模型的提请：这些码都在切换槽读写之前、由 requestSessionSwitch 的入口校验返回。
	"switch_unsupported":       "capability/vendor/model-list check rejected before the switch slot is touched",
	"model_not_listed":         "model option validation rejected before the switch slot is touched",
	"effort_not_listed":        "effort option validation rejected before the switch slot is touched",
	"acknowledgement_required": "quality-impact acknowledgement check rejected before the switch slot is touched",
	"session_ended":            "ended-session check rejected before the switch slot is touched",
	"switch_in_progress":       "applying request rejected the new one; slot unchanged",
	// 申请换权限：这些码都在建卡写库之前返回。
	"not_owner":               "permission ask owner check rejected before the card is created",
	"machine_offline":         "permission ask online check rejected before the card is created",
	"machine_outdated":        "permission ask capability check rejected before the card is created",
	"resume_unsupported":      "permission ask resume check rejected before the card is created",
	"permission_unchanged":    "permission ask target check rejected before the card is created",
	"permission_mode_invalid": "permission ask target check rejected before the card is created",
	"idempotency_conflict":    "permission ask key lookup rejected before any write",
}

type unwrittenToolError struct{ cause error }

func (e unwrittenToolError) Error() string { return e.cause.Error() }
func (e unwrittenToolError) Unwrap() error { return e.cause }
func beforeToolEffect(err error) error {
	if err == nil || derivedNoEffectReasons[err.Error()] == "" {
		return err
	}
	return unwrittenToolError{err}
}
func toolWroteNothing(err error) bool {
	var e unwrittenToolError
	return errors.As(err, &e)
}

type derivedToolCallKey struct{}
type derivedToolCall struct {
	replayed  bool
	createdAt time.Time
}

func withDerivedToolCall(ctx context.Context, meta map[string]any) context.Context {
	idem, _ := meta["idempotency"].(argcheck.Idempotency)
	if idem.Derived {
		return context.WithValue(ctx, derivedToolCallKey{}, &derivedToolCall{})
	}
	return ctx
}
func isDerivedToolCall(ctx context.Context) bool {
	call, _ := ctx.Value(derivedToolCallKey{}).(*derivedToolCall)
	return call != nil
}

// Only durable business consumers may attest to a real stored-result replay.
func markToolReplay(ctx context.Context, createdAt time.Time) {
	if call, _ := ctx.Value(derivedToolCallKey{}).(*derivedToolCall); call != nil {
		call.replayed, call.createdAt = true, createdAt
	}
}
func (a *App) completeToolArguments(ctx context.Context, meta map[string]any) string {
	idem, _ := meta["idempotency"].(argcheck.Idempotency)
	if !idem.Derived {
		return ""
	}
	call, _ := ctx.Value(derivedToolCallKey{}).(*derivedToolCall)
	idem.Replayed = call != nil && call.replayed
	meta["idempotency"] = idem
	if !idem.Replayed {
		return ""
	}
	return fmt.Sprintf("这是 %.1f 分钟前同样内容那一次的结果（已按重试处理，没有再次执行）。要重新执行，请改动内容或自带新的 idempotencyKey。", max(0, a.sessionCommands.now().Sub(call.createdAt).Minutes()))
}

// Session writes already consume their keys in their own journal (start also
// has a deterministic approval decision). Other derived tools get a business
// journal here, before their handler. Explicit calls retain their own behavior.
func (a *App) runDerivedTool(ctx context.Context, owner, name string, raw json.RawMessage, meta map[string]any, fn func() (any, error)) (any, error) {
	idem, _ := meta["idempotency"].(argcheck.Idempotency)
	name = sessiontools.Canonical(name)
	// Runtime-key retry owns a fixed 30s reservation. The general 10min journal
	// would hide coalesced=true and prevent a fresh attempt after that window.
	if !idem.Derived || name == sessiontools.RetryAgentKey || sessiontools.IsWrite(name) || sessiontools.IsConsentTool(name) ||
		sessiontools.AdminRunToolForMethod(name) != "" || a.toolReadOnly(name) {
		return fn()
	}
	return a.sessionCommands.run(ctx, owner, name, sessionToolArgs{Key: "derived-tool:" + idem.Key, Text: string(raw)}, fn, map[string]any{"idempotencyKey": idem.Key})
}

func replayNoteSuffix(note string) string {
	if note == "" {
		return ""
	}
	return "\n" + note
}

// ToolCatalog is the complete tool catalog before account-level filtering.
func (a *App) ToolCatalog() []sessiontools.Tool {
	return append(a.userSessionTools(), a.agentMCPTools(agentCredential{Scopes: agentScopes})...)
}

// The contract is authoritative: absence of IsWrite does not imply read-only.
func (a *App) toolReadOnly(name string) bool {
	name = sessiontools.Canonical(name)
	for _, tool := range a.ToolCatalog() {
		if sessiontools.Canonical(tool.Name) == name {
			return tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		}
	}
	return false
}
