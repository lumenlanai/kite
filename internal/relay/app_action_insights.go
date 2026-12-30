package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

const appActionDocReadMaxRunes = 20000

func appActionInsightsTool(name string) bool {
	switch name {
	case sessiontools.ListActionInsights, sessiontools.FindAction, sessiontools.GetActionRetroFacts,
		sessiontools.GetUsageReport, sessiontools.ReadActionDoc, sessiontools.ListActionFiles, sessiontools.ListActionLog:
		return true
	}
	return false
}

// callAppActionInsights bridges the action_insights permission to the same
// account-scoped read-only handlers agents use. It never exposes a write tool:
// every other name, declared or not, is refused as undeclared.
func (a *App) callAppActionInsights(ctx context.Context, actor string, app *appIdentity, name string, raw json.RawMessage) (any, error) {
	if !appActionInsightsTool(name) {
		a.auditAppUndeclared(actor, app, name, app.view)
		return nil, addonProblem{Code: wire.AppErrToolUndeclared}
	}
	if err := a.checkAppPermission(ctx, actor, app, name, "action_insights"); err != nil {
		return nil, err
	}
	cred := agentCredential{
		ID: "user:" + actor, Owner: actor, ClientID: app.installID,
		Scopes: []string{"machines.read", "release.read"},
	}
	if name == sessiontools.ReadActionDoc {
		out, err := a.appReadActionDoc(ctx, actor, cred, raw)
		return out, appActionInsightError(err)
	}
	if name == sessiontools.ListActionInsights {
		out, err := a.listActionInsights(ctx, cred, raw)
		return out, appActionInsightError(err)
	}
	out, err := a.agentDossierDispatch(ctx, cred, name, raw)
	return out, appActionInsightError(err)
}

// appReadActionDoc keeps the bridge text-only, clamps one page to 20,000 runes
// and pins continuation to the returned version and nextOffset.
func (a *App) appReadActionDoc(ctx context.Context, owner string, c agentCredential, raw json.RawMessage) (any, error) {
	var args struct {
		dossierTarget
		Path    string `json:"path"`
		Version int    `json:"version"`
		Offset  int    `json:"offset"`
		Limit   int    `json:"limit"`
	}
	if jsonx.DecodeStrict(raw, &args) != nil || args.Version < 0 || args.Offset < 0 || args.Limit < 0 {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	if args.Offset > 0 && args.Version == 0 {
		return nil, mcpFailure("mcp_input_invalid", "version")
	}
	if args.Limit == 0 || args.Limit > appActionDocReadMaxRunes {
		args.Limit = appActionDocReadMaxRunes
	}
	task, err := a.resolveDossierTask(ctx, owner, args.dossierTarget)
	if err != nil {
		return nil, err
	}
	doc, err := a.readActionDoc(ctx, owner, task.ID, args.Path, args.Version, args.Offset, args.Limit)
	if err != nil {
		return nil, err
	}
	if doc.Binary {
		return nil, mcpFailure("doc_binary_unsupported", "path")
	}
	machine, err := a.docMachine(ctx, c, doc.ActionDoc)
	if err != nil {
		return nil, err
	}
	return struct {
		docSlice
		PathMachine *docPathMachine `json:"pathMachine,omitempty"`
	}{doc, machine}, nil
}

// appActionInsightError maps the dossier layer's internal errors onto the app
// call contract instead of letting them fall through as mcp_upstream_error.
func appActionInsightError(err error) error {
	if err == nil {
		return nil
	}
	var missing actionDocMissing
	if errors.As(err, &missing) || errors.Is(err, errDocNotFound) || err.Error() == "doc_not_found" {
		return mcpFailure("doc_not_found", "")
	}
	if errors.Is(err, errActionNotFound) || errors.Is(err, errActionNotCodenm) || err.Error() == "action_not_found" || err.Error() == "action_not_codename" {
		return mcpFailure("action_not_found", "")
	}
	if errors.Is(err, errInvalidArguments) || err.Error() == "invalid_arguments" {
		return mcpFailure("invalid_arguments", "")
	}
	var me mcpError
	if errors.As(err, &me) {
		return err
	}
	var he hintedError
	if errors.As(err, &he) && strings.TrimSpace(he.code) != "" {
		return mcpFailure(he.code, "")
	}
	var storageFailure *storageFileError
	if errors.As(err, &storageFailure) && storageFailure.Code != "" {
		return mcpFailure(storageFailure.Code, "")
	}
	var addonErr addonProblem
	if errors.As(err, &addonErr) {
		return err
	}
	if err.Error() == "request_unavailable" || err.Error() == "not_action_host" {
		return mcpFailure(err.Error(), "")
	}
	return err
}
