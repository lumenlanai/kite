package relay

import (
	"context"
	"testing"
	"time"

	"github.com/lumenlanai/kite/wire"
)

func TestDeepSeekBalanceQuota(t *testing.T) {
	ctx := t.Context()
	app := newTestApp()
	const owner, machine, sid = "alice", "PC-dsh-balance", "s_dsh_balance"
	dc := seedOwnedMachine(app, owner, machine, "")
	dc.agentQuotaCap = true
	app.registry.Connect(machine, "host-"+machine, "/work", []AgentInfo{{
		Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: new(true),
	}}, MachineScope{})
	app.readinessKeyGapSource = func(_ context.Context, _, _, _ string) (string, bool) { return "", true }
	catalog := &wire.ReadinessCatalog{Default: wire.ReadinessSelection{Model: "deepseek-v4-pro"}, Models: []wire.ReadinessModel{{ID: "deepseek-v4-pro"}}}
	old := time.Now().Add(-6 * time.Minute).UnixMilli()
	if err := app.agentReadiness.store.Put(ctx, wire.AgentReadiness{
		Version: 1, CheckID: "rd_full", MachineID: machine, Agent: "deepseek",
		CheckedAt: old, ExpiresAt: old + wire.AgentReadinessTTLMillis, Catalog: catalog,
	}); err != nil {
		t.Fatal(err)
	}
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: sid, MachineID: machine, Agent: "deepseek", Vendor: "deepseek-harness", Transport: wire.SessionTransportACP,
	})
	web := fakeWebConn(owner, false)
	app.hub.addWeb(web)
	drain(dc)
	webRead := func(reqID, amount string, exhausted bool) wire.AgentQuotaResponse {
		t.Helper()
		force := reqID != "balance-first"
		app.handleAgentQuotaRequest(owner, web, mustFrame(t, wire.TypeAgentQuotaRequest, wire.AgentQuotaRequest{
			ReqID: reqID, SessionID: sid, Force: force, Trigger: "user",
		}))
		timeout := time.After(5 * time.Second)
		for {
			select {
			case f := <-dc.send:
				var req wire.AgentReadinessCheck
				if f.json.Type != wire.TypeAgentReadinessCheck || f.json.Decode(&req) != nil || !req.KeyBalanceOnly {
					t.Fatalf("expected a balance-only readiness request, got %v", f.json.Type)
				}
				balance := wire.ReadinessItem{ID: wire.ReadinessBalance, State: wire.ReadinessOK, Detail: &wire.ReadinessDetail{Currency: "CNY", Amount: amount}}
				if exhausted {
					balance.State, balance.Code = wire.ReadinessFailed, wire.DSRErrorQuotaExhausted
				}
				app.handleReadinessResponse(machine, mustFrame(t, wire.TypeAgentReadiness, wire.AgentReadiness{
					Version: wire.AgentReadinessVersion, CheckID: req.CheckID, MachineID: machine, Agent: "deepseek",
					Items: []wire.ReadinessItem{
						{ID: wire.ReadinessRuntime, State: wire.ReadinessOK}, {ID: wire.ReadinessKeyValid, State: wire.ReadinessOK},
						balance, {ID: wire.ReadinessCatalogItem, State: wire.ReadinessUnknown},
					},
				}))
			case f := <-web.send:
				var got wire.AgentQuotaResponse
				if f.json.Type != wire.TypeAgentQuotaResponse || f.json.Decode(&got) != nil {
					continue
				}
				want := wire.AgentQuotaBalance{Currency: "CNY", Amount: amount, Exhausted: exhausted}
				if got.SessionID != sid || got.ReqID != reqID || got.Status != wire.AgentQuotaStatusOK || len(got.Balances) != 1 || got.Balances[0] != want {
					t.Fatalf("web quota = %+v, want %+v", got, want)
				}
				return got
			case <-timeout:
				t.Fatal("balance read did not finish")
			}
		}
	}
	webRead("balance-first", "12.34", false)
	s, _ := app.sessions.Get(sid)
	view := app.sessionToolQuota(ctx, owner, s)
	if view.Status != ActionQuotaFresh || view.Balance == nil || *view.Balance != (sessionQuotaBalance{Currency: "CNY", Amount: "12.34"}) {
		t.Fatalf("MCP quota disagrees with web quota: %+v", view)
	}
	if len(dc.send) != 0 {
		t.Fatal("the second read dispatched another balance probe")
	}
	stored, ok, err := app.agentReadiness.store.Get(ctx, machine, "deepseek")
	if err != nil || !ok || stored.CheckID != "rd_full" || stored.Catalog == nil || stored.Catalog.Default.Model != "deepseek-v4-pro" {
		t.Fatalf("quota display overwrote the readiness catalogue: %+v, %v", stored, err)
	}
	webRead("balance-exhausted", "0.00", true)
	app.plugins = append(app.plugins, mcpTestWorkspacePolicy{RelayPlugin: frameTestPlugin{name: "quota-team"}})
	if got := app.deepSeekQuota(ctx, owner, "m-mcp-team-space", true); got.Status != wire.AgentQuotaStatusUnsupported || got.ErrorCode != "team_billing" {
		t.Fatalf("team quota = %+v", got)
	}
	s.Agent, s.Vendor = "grok", "grok"
	done := make(chan sessionQuotaView, 1)
	go func() { done <- app.sessionToolQuota(ctx, owner, s) }()
	select {
	case f := <-dc.send:
		var req wire.AgentQuotaRequest
		if f.json.Type != wire.TypeAgentQuotaRequest || f.json.Decode(&req) != nil {
			t.Fatalf("Grok quota request = %+v", f.json)
		}
		app.handleAgentQuotaResponse(machine, mustFrame(t, wire.TypeAgentQuotaResponse, wire.AgentQuotaResponse{
			ReqID: req.ReqID, SessionID: req.SessionID, MachineID: machine, Agent: "grok", Vendor: "grok",
			Status: wire.AgentQuotaStatusUnsupported, ErrorCode: "acp_account_quota_not_exported", Message: "This agent does not report account quota",
		}))
	case <-time.After(5 * time.Second):
		t.Fatal("missing Grok quota request")
	}
	if got := <-done; got.Status != ActionQuotaUnsupported || got.Reason != "agent_does_not_report_quota" {
		t.Fatalf("Grok quota = %+v", got)
	}
}
