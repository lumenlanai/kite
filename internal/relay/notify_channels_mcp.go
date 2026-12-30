package relay

import (
	"context"
	"encoding/json"
	"strings"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// notifyChannelsDisabled is the one edition gate for per-member notification
// channels: routes, tools and the legacy channel backfill all ask it.
func (a *App) notifyChannelsDisabled() bool {
	return a == nil || a.cfg == nil || a.cfg.soloRelay() || a.caps.NotifyChannelsHidden
}

// notifyOutboundPaused reports the deployment's stop switch for outbound
// notifications.
func (a *App) notifyOutboundPaused() bool {
	return a != nil && a.cfg != nil && a.cfg.notifyOutboundPaused
}

// notifyToolsUnavailable gates the two core notification channel tools. It is
// also used by hello.ack to hide them on daemons.
func (a *App) notifyToolsUnavailable() bool {
	return a.notifyChannelsDisabled() || !a.opsEnabled()
}

func (a *App) callNotifyChannelTool(ctx context.Context, who mcpCaller, method string, raw json.RawMessage) (any, error) {
	if a.notifyToolsUnavailable() {
		return nil, addonProblem{Code: "not_available"}
	}
	switch method {
	case sessiontools.ListNotifyChannels:
		var empty struct{}
		if len(strings.TrimSpace(string(raw))) > 0 && strings.TrimSpace(string(raw)) != "null" && decodeActionArguments(raw, &empty) != nil {
			return nil, mcpError{code: "mcp_input_invalid"}
		}
		return a.notifyChannelList(ctx, who.member)
	case sessiontools.SetNotifySubscription:
		var in struct {
			InstallID string   `json:"installId"`
			Enabled   *bool    `json:"enabled"`
			Events    []string `json:"events"`
		}
		if decodeActionArguments(raw, &in) != nil || strings.TrimSpace(in.InstallID) == "" || in.Enabled == nil || in.Events == nil {
			return nil, mcpError{code: "mcp_input_invalid"}
		}
		return a.setNotifySubscription(ctx, who.member, in.InstallID, *in.Enabled, in.Events, "")
	default:
		return nil, addonProblem{Code: "unknown_tool"}
	}
}
