package notify

import (
	"encoding/json"
	"net/url"
	"strings"

	"github.com/lumenlanai/kite/wire"
)

// Target adds product navigation to the shared delivery address.
type Target wire.NotificationTarget

// TargetKinds explicitly registers every supported notification type. Tests also
// inspect producer sites so adding a type requires choosing its destination.
var TargetKinds = map[string]string{
	"bot.missed": "bot", "bot.failed": "bot", "bot.paused": "bot", "bot.result": "bot",
	"container.archived": "container", "container.delete_soon": "container",
	TypeAgentKeyMachineUsed: "machine",
	TypeTurnDone:            "session", TypeSessionDone: "session", TypeLaneStarted: "session", TypeSessionBlocked: "session",
	"question.request": "session", "permission.request": "session", "review.request": "decision",
	TypeAgentNotice: "session", TypeDecisionRequested: "decision",
	TypeCreateJobDone: "create", TypeCreateJobFailed: "create",
	TypeActionDecisionRequested: "action", TypeActionSettled: "action",
	TypeDebugTunnelAsk: "debugAsk", "machine.offline": "machine", "machine.upgrade_waiting": "machine.upgrade",
	TypeShareGranted: "share", "share.revoked": "share",
	TypeSecurityCrossTenant: "security", "security.new_device": "security", "authz.pending": "security",
	"announcement": "announcement", "system.announcement": "announcement",
	TypeReleaseDone: "release", TypeReleaseAttention: "release", TypeReleaseRequest: "release", TypeSecretRequested: "secret",
	TypeAccessRequested: "decision", "delegation.done": "delegation", "delegation.failed": "delegation",
}

func TargetFor(typ, id string, payload json.RawMessage) Target {
	var p map[string]json.RawMessage
	_ = json.Unmarshal(payload, &p)
	var t Target
	if json.Unmarshal(p["target"], &t) == nil && validTargetKind(t.Kind) && targetKindAllowed(typ, t.Kind) {
		return t
	}
	value := func(k string) string { var s string; _ = json.Unmarshal(p[k], &s); return strings.TrimSpace(s) }
	t = Target{Kind: TargetKinds[typ]}
	switch t.Kind {
	case "create":
		t.SeriesID = value("seriesId")
		t.WorkID = value("workId")
	case "container":
		t.ContainerID = value("containerId")
	case "machine", "machine.upgrade":
		t.MachineID = value("machineId")
	case "session", "action", "delegation", "decision":
		t.SessionID = value("sessionId")
		t.ActionProjectID = value("actionProjectId")
		t.DecisionID = value("decisionId")
		t.ViewID = value("viewId")
		if t.ActionProjectID != "" {
			t.Kind = "action"
		} else if t.DecisionID != "" || t.ViewID != "" {
			t.Kind = "decision"
		}
	case "debugAsk":
		t.AskID = value("askId")
		if t.AskID == "" {
			t.AskID = id
		}
	case "security":
		t.Section = value("section")
		if t.Section == "" {
			t.Section = "audit"
		}
		if typ == "authz.pending" {
			t.Section = "pending"
		}
	case "release":
		t.RunID = value("runId")
	case "bot":
		t.BotID, t.RunID = value("botId"), value("runId")
	case "secret":
		t.SecretRequestID = value("secretRequestId")
	case "announcement":
		t.NotificationID = id
	case "settings":
		t.Tab = "storage"
	case "share":
	default:
		t = Target{Kind: "announcement", NotificationID: id}
	}
	return t
}

// Workflow
// notifications may focus an action or decision instead of their session.
func targetKindAllowed(typ, kind string) bool {
	expected := TargetKinds[typ]
	if expected == "" {
		return kind == "announcement"
	}
	if kind == expected {
		return true
	}
	switch expected {
	case "session", "action", "decision", "delegation":
		return kind == "action" || kind == "decision"
	}
	return false
}

func validTargetKind(k string) bool {
	switch k {
	case "create", "container", "machine", "machine.upgrade", "session", "action", "decision", "debugAsk", "share", "security", "delegation", "announcement", "release", "secret", "debug", "settings", "bot":
		return true
	}
	return false
}

// Route is the only Go kind-to-route table. A configured web root may be
// supplied for outbound channels; an empty root returns a relative route.
func (t Target) Route(webRoot string) string {
	esc := targetEscape
	route := "/"
	switch t.Kind {
	case "create":
		var query []string
		if t.SeriesID != "" {
			query = append(query, "series="+esc(t.SeriesID))
		}
		if t.WorkID != "" {
			query = append(query, "work="+esc(t.WorkID))
		}
		route = "/create"
		if len(query) > 0 {
			route += "?" + strings.Join(query, "&")
		}
	case "container":
		route = "/devices"
		if t.ContainerID != "" {
			route += "?container=" + esc(t.ContainerID)
		}

	case "machine", "machine.upgrade":
		route = "/devices"
		if t.MachineID != "" {
			route += "?machine=" + esc(t.MachineID)
			if t.Kind == "machine.upgrade" {
				route += "&upgrade=1"
			}
		}
	case "session":
		route = "/actions"
		if t.SessionID != "" {
			route += "?session=" + esc(t.SessionID)
		}
	case "action":
		route = "/actions"
		if t.ActionProjectID != "" {
			route += "?project=" + esc(t.ActionProjectID)
		}
	case "decision":
		route = "/?dialog=waiting"
		focus := ""
		if t.DecisionID != "" {
			focus = "decision:" + t.DecisionID
		} else if t.SessionID != "" {
			focus = "session:" + t.SessionID
		} else if t.ViewID != "" {
			focus = "view:" + t.ViewID
		}
		if focus != "" {
			route += "&dialogFocus=" + esc(focus)
		}
	case "settings":
		if t.Tab != "" {
			route = "/?settings=" + esc(t.Tab)
		}
	case "debug", "debugAsk":
		route = "/apps/debug-pages"
		if t.AskID != "" {
			route += "?ask=" + esc(t.AskID)
		}
	case "share":
		route = "/?dialog=shares"
	case "security":
		section := t.Section
		if section != "pending" && section != "manage" && section != "audit" {
			section = "pending"
		}
		route = "/trust?section=" + section
	case "delegation":
		route = "/trust?section=audit"
		if t.ActionProjectID != "" {
			route = "/actions?project=" + esc(t.ActionProjectID)
		}
	case "secret":
		route = "/keys"
		if t.SecretRequestID != "" {
			route += "?request=" + esc(t.SecretRequestID)
		}
	case "announcement":
		if t.NotificationID != "" {
			route = "/?notification=" + esc(t.NotificationID)
		}
	case "release":
		route = "/release"
		if t.RunID != "" {
			route += "?run=" + esc(t.RunID)
		}
	case "bot":
		route = "/automations?automation=" + esc(t.BotID)
		if t.RunID != "" {
			route += "&run=" + esc(t.RunID)
		}
	}
	return strings.TrimRight(webRoot, "/") + route
}

// AppRoute keeps the established session/action dialect for installed
// shells. New destinations carry exactly the same query as their Web route.
func (t Target) AppRoute() string {
	switch t.Kind {
	case "session":
		return "lumenlan://kite/session?sid=" + targetEscape(t.SessionID)
	case "action":
		return "lumenlan://kite/action?pid=" + targetEscape(t.ActionProjectID)
	case "share":
		return "lumenlan://kite/shares"
	}
	return "lumenlan://kite" + t.Route("")
}

// WithTarget enriches new emissions without altering historical rows. The old
// upgrade version string is retained under targetVersion during transition.
func (r Rules) WithTarget(typ, id string, raw json.RawMessage) json.RawMessage {
	var p map[string]any
	_ = json.Unmarshal(raw, &p)
	if p == nil {
		p = map[string]any{}
	}
	if typ == "machine.upgrade_waiting" {
		if version, ok := p["target"].(string); ok {
			p["targetVersion"] = version
		}
	}
	p["target"] = r.TargetFor(typ, id, raw)
	out, _ := json.Marshal(p)
	return out
}

// Match encodeURIComponent in the shared Web fixture, including spaces.
func targetEscape(s string) string {
	return strings.NewReplacer("+", "%20", "%21", "!", "%27", "'", "%28", "(", "%29", ")", "%2A", "*").Replace(url.QueryEscape(s))
}

// PublicTarget projects both historical and newly stored payloads without
// rewriting storage. Only target moves: other legacy field types stay intact.
func (r Rules) PublicTarget(typ, id string, raw json.RawMessage) (Target, json.RawMessage) {
	target := r.TargetFor(typ, id, raw)
	var p map[string]json.RawMessage
	if json.Unmarshal(raw, &p) != nil || p == nil {
		return target, raw
	}
	if typ == "machine.upgrade_waiting" {
		var version string
		if json.Unmarshal(p["target"], &version) == nil && version != "" {
			p["targetVersion"] = p["target"]
		}
	}
	delete(p, "target")
	out, _ := json.Marshal(p)
	return target, out
}
