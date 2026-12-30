package relay

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func botMethodAllowed(method string) bool {
	return sessiontools.BotToolAllowlist[sessiontools.Canonical(method)]
}

func (identity mcpSessionIdentity) botAllowsService(service mcpService) bool {
	return identity.botRunID == "" || slices.Contains(identity.botServices, service.ID)
}

// A recognized automation identity always takes this branch, including when its
// run is no longer eligible to make tool calls.
func (a *App) botToolCaller(ctx context.Context, machine, id string) (botCaller, bool, error) {
	var caller botCaller
	var run botRunRow
	var err error
	if strings.HasPrefix(id, headlessLeadReqPrefix) {
		call, ok := a.headlessLeadReqs.activeCall(id)
		if !ok || call.Kind != HeadlessKindBot {
			return caller, false, nil
		}
		caller, err = a.botRunIdentityFor(ctx, call.Owner, machine, id)
		return caller, true, err
	}
	sess, ok := a.sessions.Get(id)
	if !ok || sess.Purpose != wire.SessionPurposeAutomation {
		return caller, false, nil
	}
	if sess.MachineID != machine || !sess.Running || a.bots == nil || !a.ownsMachine(sess.StartedBy, machine) {
		return caller, true, errActionSessionIdentity
	}
	run, err = a.bots.runBySession(ctx, sess.StartedBy, id)
	if err != nil || run.State != "running" {
		return caller, true, errActionSessionIdentity
	}
	return botCaller{owner: run.Owner, botID: run.BotID, runID: run.RunID}, true, nil
}

func (a *App) callAutomationTool(ctx context.Context, caller botCaller, method string, raw json.RawMessage) (any, error) {
	if !a.botsEnabled() {
		return nil, errors.New("mcp_feature_off")
	}
	if !botMethodAllowed(method) {
		return nil, errBotToolNotAllowed
	}
	if _, err := a.bots.get(ctx, caller.owner, caller.botID); err != nil {
		return nil, err
	}
	switch {
	case sessiontools.BotToolForMethod(method) != "":
		return a.callBotService(ctx, caller, method, raw)
	case sessiontools.IsRead(method):
		return a.sessionToolRead(ctx, caller.owner, method, raw)
	case sessiontools.GroupToolReadOnly(method):
		return a.callGroupService(ctx, groupCaller{Owner: caller.owner}, method, raw)
	case sessiontools.IsDossierRead(method):
		return a.agentDossierTool(ctx, agentCredential{Owner: caller.owner, Scopes: agentScopes}, method, raw)
	case isMemoryToolMethod(method):
		return a.handleMemoryToolRequest(ctx, caller.owner, "", method, raw)
	}
	return nil, errBotToolNotAllowed
}
