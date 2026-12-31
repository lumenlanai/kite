package relay

import (
	"context"
	"encoding/json"
	"errors"
	"sync"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/mcptools/argcheck"
)

func checkToolArguments(tools []sessiontools.Tool, name, sessionID string, raw json.RawMessage, transport ...bool) (json.RawMessage, []string, error) {
	return sessiontools.CheckToolArguments(tools, name, sessionID, raw, transport...)
}
func toolArgumentDetail(err error) json.RawMessage {
	switch err.Error() {
	case "confirmation_moved", "idempotency_key_reused":
		raw, _ := json.Marshal(map[string]any{"error": err.Error(), "code": err.Error(), "retryable": false})
		return raw
	}
	var moved *sessiontools.MovedMCPOpError
	if errors.As(err, &moved) {
		raw, _ := json.Marshal(map[string]any{"error": moved.Error(), "code": moved.Error(), "use": moved.Use, "retryable": false})
		return raw
	}
	var invalidBot botFieldError
	if errors.As(err, &invalidBot) {
		raw, _ := json.Marshal(map[string]string{"field": invalidBot.field})
		return raw
	}
	var part resumePartError
	if errors.As(err, &part) {
		raw, _ := json.Marshal(map[string]any{"error": part.Error(), "part": part.Part, "retryAfterSec": 5})
		return raw
	}
	var coverage *laneCoverageError
	if errors.As(err, &coverage) {
		raw, _ := json.Marshal(coverage)
		return raw
	}
	var laneInput laneInputError
	if errors.As(err, &laneInput) {
		raw, _ := json.Marshal(laneInput.argumentError())
		return raw
	}
	var merge intakeMergeTargetError
	if errors.As(err, &merge) {
		raw, _ := json.Marshal(map[string]any{"error": merge.code, "validFormats": intakeMergeValidFormats, "openTodos": merge.OpenTodos})
		return raw
	}
	var group *groupMCPError
	if errors.As(err, &group) {
		detail := map[string]any{"error": group.code, "code": group.code}
		if group.latest != nil {
			detail["latestVersion"] = *group.latest
		}
		raw, _ := json.Marshal(detail)
		return raw
	}
	var storage *storageFileError
	if errors.As(err, &storage) {
		detail := map[string]any{}
		for k, v := range storage.Fields {
			detail[k] = v
		}
		detail["error"] = storage.Code
		raw, _ := json.Marshal(detail)
		return raw
	}
	var missingDoc actionDocMissing
	if errors.As(err, &missingDoc) {
		raw, _ := json.Marshal(missingDoc)
		return raw
	}
	var ahead dossierRevisionAhead
	if errors.As(err, &ahead) {
		raw, _ := json.Marshal(ahead)
		return raw
	}
	var objects *dossierConflictError
	if errors.As(err, &objects) {
		raw, _ := json.Marshal(map[string]any{"error": "conflict", "dossierRevision": objects.Revision, "conflicts": objects.Conflicts})
		return raw
	}
	var rule *ruleError
	if errors.As(err, &rule) {
		raw, _ := json.Marshal(rule.detail())
		return raw
	}
	var args *argcheck.ArgError
	if errors.As(err, &args) {
		raw, _ := json.Marshal(args)
		return raw
	}
	var missing criterionRefMissingError
	if errors.As(err, &missing) {
		raw, _ := json.Marshal(missing.detail())
		return raw
	}
	return nil
}
func normalizedMeta(notes []string) map[string]any {
	if len(notes) == 0 {
		return nil
	}
	return map[string]any{"normalized": notes}
}

func (a *App) actionArgumentTools(sessionID string) []sessiontools.Tool {
	// Schemas are selected by channel, independently of client/daemon versions.
	tools := append(sessiontools.AgentTools(), sessiontools.DossierTools()...)
	tools = append(tools, sessiontools.LoopTools(false, a.extraDecisionKinds()...)...)
	tools = append(tools, sessiontools.SecretTools(false)...)
	tools = append(tools, userActionTools()...)
	if s, ok := a.sessions.Get(sessionID); ok {
		c := agentCredential{ID: "session:" + s.ID, Source: "session", Scopes: agentScopes}
		tools = append(tools, a.withContributedAgentTools(a.catalog.agentTools(c, a.extraDecisionKinds()...), c)...)
		// 会话通道的记忆三件与 daemon 给会话列的是同一份（write 带 evidence），不经远程面那份。
		for _, tool := range sessiontools.MemoryTools(true) {
			if agentToolAllowed(c, tool.Name) {
				tools = append(tools, tool)
			}
		}
	}
	if a.hasTeamPolicy() {
		if proposal := a.gatedTools[sessiontools.TeamProposeMemory]; proposal.call != nil {
			tools = append(tools, proposal.Tool)
		}
	}
	tools = a.editionToolContracts(tools)
	for _, name := range a.gatedOrder {
		if tool := a.gatedTools[name]; tool.Conversation {
			tools = append(tools, a.surfaceTool(tool.Tool))
		}
	}
	return tools
}
func actionArgumentToolName(method string) string {
	if isMemoryToolMethod(method) {
		return method
	}
	if tool := sessiontools.DossierToolForMethod(method); tool != "" {
		return tool
	}
	if tool := sessiontools.LoopToolForMethod(method); tool != "" {
		return tool
	}
	if tool := sessiontools.SecretToolForMethod(method); tool != "" {
		return tool
	}
	switch method {
	case actionMethodListActions:
		return userToolListActions
	case actionMethodGetAction:
		return userToolGetAction
	}
	return method
}

// Identity is supplied only by authenticated transport state. A session has the
// same namespace on HTTP and wire; credential IDs never alias session IDs.
func (a *App) prepareToolArguments(ctx context.Context, tools []sessiontools.Tool, name, owner, caller, sessionID string, raw json.RawMessage, transport bool, authorize ...func() error) (context.Context, json.RawMessage, map[string]any, error) {
	ctx = withStartCallerFacts(ctx)
	// HTTP management and conversation declarations already passed through surfaceTool.
	if a.hasTeamPolicy() && !sessiontools.IsMCPManagementSurface(name) && !a.gatedTools[name].Conversation {
		for _, tool := range tools {
			if tool.Name == name {
				tools = []sessiontools.Tool{a.policySchema(tool)}
				break
			}
		}
	}
	if name == sessiontools.GetSkill {
		for _, tool := range tools {
			if tool.Name == name {
				tools = []sessiontools.Tool{a.presentSkillTool(tool)}
				break
			}
		}
	}
	var idem argcheck.Idempotency
	facts := argcheck.CallerFacts{SessionID: sessionID, Transport: transport, Idempotency: &idem}
	readOnly := false
	for _, tool := range tools {
		if sessiontools.Canonical(tool.Name) == sessiontools.Canonical(name) {
			readOnly = tool.Annotations != nil && tool.Annotations.ReadOnlyHint
			break
		}
	}
	// 身份判断先于派生：没通过的调用方不领派生键，回身份拒绝，不让派生失败盖掉它。
	identityDenied := false
	facts.ResolveKey = func(tool, hash string) (argcheck.Idempotency, error) {
		for _, guard := range authorize {
			if err := guard(); err != nil {
				identityDenied = true
				return argcheck.Idempotency{}, err
			}
		}
		if readOnly {
			return argcheck.Idempotency{}, nil
		}
		return a.derivedKeys.resolve(ctx, owner, caller, tool, hash)
	}
	keyed := false
	for _, tool := range tools {
		if sessiontools.Canonical(tool.Name) == sessiontools.Canonical(name) {
			properties, _ := tool.Arguments().InputSchema["properties"].(map[string]any)
			_, keyed = properties["idempotencyKey"]
			break
		}
	}
	if !keyed {
		normalized, notes, err := checkToolArguments(tools, name, sessionID, raw, transport)
		return ctx, normalized, normalizedMeta(notes), err
	}
	normalized, notes, err := sessiontools.CheckToolArgumentsForCaller(tools, name, facts, raw)
	if identityDenied {
		return ctx, nil, nil, actionError("session_identity_denied", "session_identity_denied")
	}
	if err != nil && err.Error() == "confirmation_moved" {
		a.audit.Log(AuditEntry{Kind: AuditReviewRequest, Actor: owner, SessionID: sessionID, Target: name, Result: "moved", Detail: "reason=confirmation_moved"})
	}
	var argumentError *argcheck.ArgError
	if name == sessiontools.DispatchLane && errors.As(err, &argumentError) && argumentError.ExampleTool == sessiontools.UpdateActionDossier && sessionID != "" {
		var target dossierTarget
		if json.Unmarshal(normalized, &target) == nil {
			if task, targetErr := a.resolveDossierTask(ctx, owner, target); targetErr == nil && task.MainSessionID == sessionID {
				if example, ok := argumentError.Example.(map[string]any); ok {
					example["expectedRevision"] = task.DossierRev
				}
			}
		}
	}
	if name == sessiontools.SubmitForReview && errors.As(err, &argumentError) && sessionID != "" {
		for _, problem := range argumentError.Problems {
			if problem.Path != "laneKey" || problem.Issue != "missing" {
				continue
			}
			session, found := a.sessions.Get(sessionID)
			example, usable := argumentError.Example.(map[string]any)
			if found && usable && validLaneKey(session.TaskLane) {
				example["laneKey"] = session.TaskLane
				if payload, ok := example["payload"].(map[string]any); ok && payload["lanes"] != nil {
					payload["lanes"] = []string{session.TaskLane}
				}
				if example["actionId"] == "tk_example" && session.TaskID != "" {
					example["actionId"] = session.TaskID
				}
			}
		}
	}
	meta := normalizedMeta(notes)
	if idem.Key != "" {
		if meta == nil {
			meta = map[string]any{}
		}
		meta["idempotency"] = idem
	}
	return ctx, normalized, meta, err
}

// One authenticated start call shares the branch facts used for normalization
// and execution. Never serialize them or reuse them across separate requests.
type startCallerFactsKey struct{}
type startCallerFacts struct {
	once      sync.Once
	identity  string
	task      AgentTask
	inSession bool
	err       error
}

func (a *App) startCaller(ctx context.Context, c agentCredential) (AgentTask, bool, error) {
	facts, ok := ctx.Value(startCallerFactsKey{}).(*startCallerFacts)
	if !ok {
		return a.actionMainCaller(ctx, c)
	}
	identity := c.Owner + "\x00" + callerSessionOf(c) + "\x00" + c.ID
	facts.once.Do(func() {
		facts.identity = identity
		facts.task, facts.inSession, facts.err = a.actionMainCaller(ctx, c)
	})
	if facts.identity != identity {
		return a.actionMainCaller(ctx, c)
	}
	return facts.task, facts.inSession, facts.err
}

func withStartCallerFacts(ctx context.Context) context.Context {
	if _, ok := ctx.Value(startCallerFactsKey{}).(*startCallerFacts); ok {
		return ctx
	}
	return context.WithValue(ctx, startCallerFactsKey{}, &startCallerFacts{})
}
