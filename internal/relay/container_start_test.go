package relay

import (
	"encoding/json"
	"errors"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestContainerStartDenialOwnership(t *testing.T) {
	a := newTestApp()
	a.containerSessions = &containerSessionEngine{host: a}
	audit := NewMemAudit(100)
	a.audit = audit
	owner, other := fakeWebConn("owner", false), fakeWebConn("other", false)
	a.hub.addWeb(owner)
	a.hub.addWeb(other)
	a.containerSessions.DenyWebContainerStart("owner", "", "", wire.SessionStart{ContainerID: "dc_fixture", RequestID: "team-denial"},
		containerStartFailure("team.dispatch", errors.New("team_model_key_missing")))
	select {
	case msg := <-owner.send:
		var denied wire.SessionError
		if msg.json.Type != wire.TypeSessionError || msg.json.Decode(&denied) != nil || denied.Code != "team_model_key_missing" {
			t.Fatalf("team code was rewritten: %+v", denied)
		}
	default:
		t.Fatal("owner did not receive a team denial")
	}
	rows := audit.Query(AuditQuery{Kind: AuditSessionStart})
	if len(rows) != 1 {
		t.Fatalf("expected one denial audit, got %d", len(rows))
	}
	var detail map[string]any
	if json.Unmarshal([]byte(rows[0].Detail), &detail) != nil || detail["originalCode"] != "team_model_key_missing" ||
		detail["cause"] != "team_model_key_missing" || detail["stage"] != "team.dispatch" {
		t.Fatalf("missing original audit details: %s", rows[0].Detail)
	}
	// The target has no machine yet. Even a spoofed machine must not select recipients.
	for _, machine := range []string{"", "other-machine"} {
		a.handleWebCommandCtx("owner", "", "", owner, mustFrame(t, wire.TypeSessionStart, wire.SessionStart{ContainerID: "dc_fixture", MachineID: machine, RequestID: "owner-request"}))
		select {
		case msg := <-owner.send:
			var denied wire.SessionError
			if msg.json.Type != wire.TypeSessionError || msg.json.Decode(&denied) != nil || denied.RequestID != "owner-request" {
				t.Fatal("owner lost denial", msg.json)
			}
		default:
			t.Fatal("owner got no denial")
		}
		select {
		case msg := <-other.send:
			t.Fatal("cross-owner start error", msg.json)
		default:
		}
	}
}
