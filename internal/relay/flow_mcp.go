package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/kit/agenttext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// The flow tools of agents and applications. They call what the web calls; who
// is asking comes from the credential, never from the arguments.

// flowWorker reports a call from a worker, a one-off one included: it is given
// none of these tools.
func (a *App) flowWorker(sessionID string) bool {
	if strings.HasPrefix(sessionID, headlessLeadReqPrefix) {
		return true
	}
	session, found := a.sessions.Get(sessionID)
	return found && session.ActionRole == wire.ActionRoleWorker
}

// A tool reads less of a log at once than a page does.
const flowToolLogLines = 50

func (a *App) flowToolCaller(ctx context.Context, who mcpCaller) flows.Caller {
	locale := a.accountAgentLocale(who.member)
	if who.app != nil {
		name := a.appDisplayName(ctx, who.app.installID, locale)
		if name == "" {
			name = who.app.name
		}
		return flows.Caller{Kind: flows.CallerApp, Owner: who.member, InstallID: who.app.installID,
			Actor: wire.OpsActor{Kind: "app", Name: name, AppName: name}}
	}
	return flows.Caller{Kind: flows.CallerAgent, Owner: who.member, SessionID: who.session,
		Actor: wire.OpsActor{Kind: "agent", SessionID: who.session, Name: a.opsAgentName(locale, who.session, who.askerName)}}
}

// ownFlow refuses an application a flow that is not its own, as if there were
// none.
func (a *App) ownFlow(ctx context.Context, owner string, scope flowRunScope, flowID string) error {
	if scope.kind != flows.CallerApp {
		return nil
	}
	f, err := a.flowDefs().flow(ctx, owner, flowID)
	if err == nil && !scope.own(f.App) {
		err = flowRefusal(wire.FlowErrNotFound)
	}
	return err
}

// flowArguments refuses unknown fields and says which: a misspelt one would be
// dropped. The decoder's own words are not passed on.
func flowArguments(raw json.RawMessage, into any) error {
	if len(raw) == 0 {
		raw = json.RawMessage(`{}`)
	}
	if err := decodeActionArguments(raw, into); err != nil {
		refused := flowRefusal(wire.FlowErrInvalid)
		problem := wire.FlowProblem{Field: "arguments", Code: "invalid"}
		if name, unknown := strings.CutPrefix(err.Error(), "json: unknown field "); unknown {
			problem.Field = strings.Trim(name, `"`)
		}
		refused.Problems = []wire.FlowProblem{problem}
		return refused
	}
	return nil
}

func (a *App) callFlowTool(ctx context.Context, who mcpCaller, method string, raw json.RawMessage) (any, error) {
	caller := a.flowToolCaller(ctx, who)
	scope, err := a.flowReadScope(ctx, caller)
	if err != nil {
		return nil, err
	}
	switch method {
	case sessiontools.SaveFlow:
		var in wire.SaveFlow
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		saved, err := a.saveFlow(ctx, caller.Owner, caller.Actor, in)
		if err != nil {
			return nil, err
		}
		against := -1
		if in.BaseVersion > 0 {
			against = in.BaseVersion
		}
		return a.flowDetail(ctx, caller.Owner, saved.FlowID, saved.Version, against)
	case sessiontools.ListFlows:
		var in struct {
			App, After string
			Limit      int
		}
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		if scope.kind == flows.CallerApp {
			if in.App != "" && in.App != scope.app {
				return wire.FlowPage{Flows: []wire.Flow{}}, nil
			}
			in.App = scope.app
		}
		return a.flowPage(ctx, caller.Owner, in.App, in.After, in.Limit)
	case sessiontools.GetFlow:
		var in struct {
			FlowID  string
			Version int
			Against *int
		}
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		if err := a.ownFlow(ctx, caller.Owner, scope, in.FlowID); err != nil {
			return nil, err
		}
		against := -1
		if in.Against != nil {
			against = *in.Against
		}
		return a.flowDetail(ctx, caller.Owner, in.FlowID, in.Version, against)
	case sessiontools.PreviewFlowRun:
		var in wire.RunInput
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		if err := a.ownFlow(ctx, caller.Owner, scope, in.FlowID); err != nil {
			return nil, err
		}
		frozen, err := a.previewFlow(ctx, caller.Owner, in)
		return frozen.Plan, err
	case sessiontools.RequestFlowRun:
		var in wire.RequestRun
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		return a.flowRequest(ctx, caller, in)
	case sessiontools.GetFlowRun:
		var in struct {
			RunID, StepID string
			Plan          bool
			After, Before *int64
			Limit         int
		}
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		run, err := a.flowReadRun(ctx, caller, in.RunID, in.Plan)
		if err != nil {
			return nil, err
		}
		if in.Limit <= 0 {
			in.Limit = flowToolLogLines
		}
		log, err := a.flowReadEvents(ctx, caller, in.RunID, flowEventQuery{stepID: in.StepID, after: in.After, before: in.Before, limit: in.Limit})
		if err != nil {
			return nil, err
		}
		return map[string]any{"run": run, "log": log}, nil
	case sessiontools.ListFlowRuns:
		var in struct {
			ProductID, Kind, App, After string
			Active                      *bool
			Limit                       int
		}
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		return a.flowListRuns(ctx, caller, flowRunQuery{productID: in.ProductID, kind: in.Kind, app: in.App, active: in.Active, limit: in.Limit}, in.After)
	case sessiontools.ControlFlowRun:
		var in struct {
			RunID, Action string
			ExpectedRev   int64
		}
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		return a.flowControl(ctx, caller, in.RunID, in.Action, in.ExpectedRev)
	case sessiontools.ListFlowGrants:
		var in struct{ FlowID string }
		if err := flowArguments(raw, &in); err != nil {
			return nil, err
		}
		// An application names the flow, and it has to be its own.
		if scope.kind == flows.CallerApp {
			if err := a.ownFlow(ctx, caller.Owner, scope, in.FlowID); err != nil {
				return nil, err
			}
		}
		return a.listFlowGrants(ctx, caller.Owner, in.FlowID)
	}
	return nil, actionError("unknown_tool", "")
}

// flowToolRefusal words a refusal for a tool: the code, what to do next, and
// everything needed to act on it.
func flowToolRefusal(err error, en bool) (code, next string, detail json.RawMessage, ok bool) {
	var refused *flows.Error
	if !errors.As(err, &refused) {
		return "", "", nil, false
	}
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	next = agenttext.T(locale, "flow.agent.next."+refused.Code, nil)
	detail, _ = json.Marshal(struct {
		wire.FlowErrorResponse
		Next string `json:"next"`
	}{refused.FlowErrorResponse, next})
	return refused.Code, next, detail, true
}
