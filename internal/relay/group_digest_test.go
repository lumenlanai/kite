package relay

import (
	"net/http"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestMemberGetsOnlyNewMessagesSinceLastAsk(t *testing.T) {
	app := newTestApp()
	go app.runGroupWorker(t.Context())
	const machine = "group-digest"
	dc := seedOwnedMachine(app, groupTestOwner, machine, "")
	seedTUISession(t, app, machine, "group-digest-a", "claude-code")
	seedTUISession(t, app, machine, "group-digest-b", "claude-code")
	api := groupHTTPFor(t, app)
	group := api.create("group-digest-a", "group-digest-b")
	path := "/v1/groups/" + group.GroupID
	first, second := groupReadDelivery(t, dc), groupReadDelivery(t, dc)
	groupFinishDelivery(t, app, dc, machine, first, "上一包的独有正文")
	groupFinishDelivery(t, app, dc, machine, second, "跳过")
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		for _, m := range view.Members {
			if m.State == "thinking" || m.State == "queued" {
				return false
			}
		}
		return len(view.Members) == 2
	})
	firstID := ""
	for _, m := range group.Members {
		if m.SessionID == first.SessionID {
			firstID = m.MemberID
		}
	}
	api.json(http.MethodPost, path+"/messages", map[string]any{"text": "这一包的新问题", "mentions": []string{firstID}}, nil)
	next := groupReadDelivery(t, dc)
	if next.SessionID != first.SessionID || !strings.Contains(next.Text, "这一包的新问题") || strings.Contains(next.Text, "上一包的独有正文") {
		t.Fatalf("unexpected next digest: %+v", next)
	}

	next = groupReadyDelivery(t, app, dc, machine, next)
	app.noteSessionDelivered(machine, wire.TermDelivered{
		SessionID: next.SessionID, DeliveryID: next.DeliveryID, Generation: next.Generation, Outcome: wire.DeliverWritten,
	})
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		for _, member := range view.Members {
			if member.MemberID == firstID {
				return member.State == "thinking"
			}
		}
		return false
	})
	app.noteSessionDelivered(machine, wire.TermDelivered{
		SessionID: next.SessionID, DeliveryID: next.DeliveryID, Generation: next.Generation,
		Outcome: wire.DeliverFailed, Reason: "submit_not_taken",
	})
	groupWaitView(t, api, path, func(view wire.GroupView) bool {
		for _, member := range view.Members {
			if member.MemberID == firstID {
				return member.State == "failed"
			}
		}
		return false
	})
	api.json(http.MethodPost, path+"/messages", map[string]any{"text": "超时重试", "mentions": []string{firstID}}, nil)
	retried := groupReadDelivery(t, dc)
	if retried.SessionID != first.SessionID || !strings.Contains(retried.Text, "这一包的新问题") ||
		!strings.Contains(retried.Text, "超时重试") || strings.Contains(retried.Text, "上一包的独有正文") {
		t.Fatalf("failed delivery advanced the digest cursor: %+v", retried)
	}
}
