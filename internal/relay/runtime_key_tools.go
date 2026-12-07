package relay

import (
	"context"
	"encoding/json"
	"errors"

	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func (a *App) agentKeyMCP(ctx context.Context, c agentCredential, name string, raw json.RawMessage) (any, error) {
	if a.agentKeys == nil {
		return nil, errors.New("unsupported")
	}
	var in agentKeyRequest
	if jsonx.DecodeStrict(raw, &in) != nil || in.Agent == "" {
		return nil, errAgentKeyInvalid
	}
	if name != sessiontools.GetAgentKeyStatus && a.isDemoActor(c.Owner) {
		return nil, errors.New("demo_denied")
	}
	caller := c.ID
	if sid := callerSessionOf(c); sid != "" {
		caller = "session:" + sid
	}
	switch name {
	case sessiontools.GetAgentKeyStatus:
		if in.Agent != "deepseek" {
			return map[string]any{"status": "unsupported"}, nil
		}
		_ = a.agentKeys.Recheck(ctx, c.Owner, true)
		return a.agentKeyStatus(ctx, c)
	case sessiontools.RequestAgentKey:
		return a.agentKeys.RequestDecision(ctx, c.Owner, caller, "request", in)
	case sessiontools.StopAgentKey:
		return a.agentKeys.RequestDecision(ctx, c.Owner, caller, "stop", in)
	case sessiontools.RetryAgentKey:
		if in.Agent != "deepseek" {
			return map[string]any{"accepted": false, "coalesced": false}, nil
		}
		owner, owned, err := lookupMachineOwner(a.authn, in.MachineID)
		if err != nil {
			return nil, err
		}
		if !owned || owner != c.Owner || !a.agentMachineAllowed(c, in.MachineID) {
			return nil, errors.New("machine_denied")
		}
		coalesced, err := a.agentKeys.reserveRetry(ctx, c.Owner, in.MachineID)
		if err != nil {
			return nil, err
		}
		if coalesced {
			return map[string]any{"accepted": true, "coalesced": true}, nil
		}
		_ = a.agentKeys.Recheck(ctx, c.Owner, true)
		response, refused, _ := a.refreshAgentRunOptions(ctx, in.MachineID, "deepseek", c.Owner)
		return retryAgentKeyResult(response, refused), nil
	}
	return nil, errors.New("unknown_tool")
}
