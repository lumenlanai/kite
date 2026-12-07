package relay

import (
	"encoding/json"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

type billingFamilyFixture struct{ relaytest.MCPPlugin }

func (billingFamilyFixture) DecisionFamilies() []ext.DecisionFamily {
	return []ext.DecisionFamily{{
		Family: "container_billing", ContextField: "containerBilling", Prefix: "cb_",
		Choices: []ext.DecisionChoice{
			{Code: "approve", Stored: "Turn on"},
			{Code: "reject", Stored: "Not now"},
		},
	}}
}

func TestEditionDecisionFrame(t *testing.T) {
	const cloudPayload = `{"containerBilling":{"scopes":["runtime"],"filingNo":""},"id":"cb_fixture","kind":"container_billing","status":"answered","question":"cb","options":["Turn on","Not now"],"asker":{"kind":"session","name":""},"createdAt":"1970-01-01T00:00:00Z","answer":"Turn on","optionCodes":["approve","reject"],"answerCode":"approve","answeredBy":"user"}`
	record := ext.AgentDecision{
		ID: "cb_fixture", Context: `{"scopes":["runtime"],"filingNo":""}`, Status: ext.DecisionAnswered,
		Question: "cb", Options: []string{"Turn on", "Not now"}, Answer: "Turn on",
		CreatedAt: time.Unix(0, 0).UTC(), ResolvedBy: ext.DecisionByUser,
	}
	for _, edition := range []string{"cloud", "team", "solo"} {
		var plugins []ext.RelayPlugin
		if edition == "cloud" {
			plugins = []ext.RelayPlugin{billingFamilyFixture{relaytest.MCPPlugin{PluginName: "billing-fixture"}}}
		}
		app := NewAppWithDeps(&Config{}, zap.NewNop(), AppDeps{Plugins: plugins})
		frame, err := wire.NewFrame(wire.TypeDecisionUpdated, app.decisionViewOf(AgentDecision(record)))
		if err != nil {
			t.Fatal(err)
		}
		if edition == "cloud" {
			if string(frame.Payload) != cloudPayload {
				t.Fatalf("cloud frame %s, list %d %s", frame.Payload, 0, "")
			}
			continue
		}
		var fields map[string]json.RawMessage
		if err := json.Unmarshal(frame.Payload, &fields); err != nil {
			t.Fatal(err)
		}
		if string(fields["kind"]) != `"ask"` || fields["containerBilling"] != nil || fields["optionCodes"] != nil || fields["answerCode"] != nil {
			t.Fatalf("%s frame %s, list %d %s", edition, frame.Payload, 0, "")
		}
	}
}
