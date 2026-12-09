package relay

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func TestSessionQuotaSources(t *testing.T) {
	ctx := t.Context()
	app := newTestApp()
	const machine, sid = "PC-dsh-balance", "s_dsh_balance"
	owner := "alice"
	dc := seedOwnedMachine(app, owner, machine, "")
	app.registry.Connect(machine, "host-"+machine, "/work", []AgentInfo{{
		Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: new(true),
	}}, MachineScope{})
	keyCode := ""
	app.resolveAgentKeyPlan = func(_ context.Context, _, _, _ string) (ext.DSHPlan, string) {
		return ext.DSHPlan{Source: wire.AgentKeySourceLocal}, keyCode
	}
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
		force := reqID == "balance-exhausted"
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
						{ID: wire.ReadinessRuntime, State: wire.ReadinessOK}, {ID: wire.ReadinessKeyBound, State: wire.ReadinessOK},
						{ID: wire.ReadinessKeyValid, State: wire.ReadinessOK},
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
	view := app.sessionToolQuota(ctx, owner, s, false)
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
	team := s
	team.MachineID = "m-mcp-team-space"
	seedOwnedMachine(app, owner, team.MachineID, "")
	if got := app.sessionToolQuota(ctx, owner, team, false); got.Status != ActionQuotaUnsupported || got.Reason != "team_billing" {
		t.Fatalf("team quota = %+v", got)
	}
	keyCode = "local_key_missing"
	if got := app.sessionToolQuota(ctx, owner, s, false); got.Status != ActionQuotaUnavailable || got.Reason != "key_missing" || got.Balance != nil {
		t.Fatalf("missing DeepSeek key must not return a prior balance: %+v", got)
	}
	keyCode = ""
	for _, vendor := range []string{"deepseek-harness", "antigravity"} {
		target := ActionResourceTargetSnapshot{MachineID: machine, Vendor: vendor, Online: true}
		if got := app.queryActionQuotaWithRefresh(ctx, owner, sid, target, time.Minute, time.Minute); got.QuotaStatus != ActionQuotaUnsupported || len(dc.send) != 0 {
			t.Fatalf("action quota for %s dispatched a probe or gated dispatch: %+v", vendor, got)
		}
	}
	owner = "bob"
	dc = seedOwnedMachine(app, owner, machine, "")
	app.registry.Connect(machine, "host-"+machine, "/work", []AgentInfo{{
		Name: "deepseek", Vendor: "deepseek-harness", Installed: true, Readiness: new(true),
	}}, MachineScope{})
	web = fakeWebConn(owner, false)
	app.hub.addWeb(web)
	drain(dc)
	if got := app.deepSeekQuota(ctx, "alice", machine, false); got.ErrorCode != "not_machine_owner" || got.HasReading() {
		t.Fatalf("previous owner must not read the machine balance: %+v", got)
	}
	webRead("balance-new-owner", "8.99", false)
	dc.quotaCap = true
	const agySID = "s_agy_quota"
	mustStartLegacySessionFixture(app.sessions, wire.SessionStarted{
		SessionID: agySID, MachineID: machine, Agent: "agy", Vendor: "antigravity", Transport: wire.SessionTransportACP,
	})
	// C5-c: both MCP modes use the session quota path; refresh alone opts in.
	caller := agentCredential{Owner: owner, ID: "session:" + agySID, Source: "session", Scopes: agentScopes}
	for _, refresh := range []bool{false, true} {
		argument, trigger := "includeQuota", ""
		if refresh {
			argument, trigger = "refreshQuota", "user"
		}
		raw := json.RawMessage(`{"sessionId":"` + agySID + `","` + argument + `":true}`)
		type result struct {
			out any
			err error
		}
		waitCtx, cancel := context.WithTimeout(ctx, 5*time.Second)
		defer cancel()
		done := make(chan result, 1)
		go func() {
			out, err := app.agentToolCall(waitCtx, caller, sessiontools.Get, raw)
			done <- result{out, err}
		}()
		select {
		case f := <-dc.send:
			var req wire.AgentQuotaRequest
			if f.json.Type != wire.TypeAgentQuotaRequest || f.json.Decode(&req) != nil || req.Force != refresh || req.Trigger != trigger || req.SessionID != agySID {
				t.Fatalf("Antigravity MCP quota request = %+v", f.json)
			}
			response := wire.AgentQuotaResponse{
				ReqID: req.ReqID, SessionID: req.SessionID, MachineID: machine, Agent: req.Agent, Vendor: req.Vendor,
				Status: wire.AgentQuotaStatusUnavailable, ErrorCode: "refresh_on_request", Message: "Refresh quota on request",
			}
			if refresh {
				response.Status, response.ErrorCode, response.Message, response.FetchedAtMs = wire.AgentQuotaStatusOK, "", "", time.Now().UnixMilli()
				response.Buckets = []wire.AgentQuotaBucket{{ID: "gemini", Name: "Gemini Models", Windows: []wire.AgentQuotaWindow{{UsedPercent: 9, WindowDurationMins: 300}}}}
			}
			app.handleAgentQuotaResponse(machine, mustFrame(t, wire.TypeAgentQuotaResponse, response))
		case early := <-done:
			t.Fatalf("quota tool returned without dispatching: %+v, %v", early.out, early.err)
		case <-waitCtx.Done():
			t.Fatal("missing Antigravity MCP quota request")
		}
		got := <-done
		payload, _ := got.out.(map[string]any)
		quota, ok := payload["agentQuota"].(sessionQuotaView)
		if got.err != nil || !ok || (!refresh && (quota.Status != ActionQuotaUnavailable || quota.Reason != "refresh_on_request")) {
			t.Fatalf("Antigravity MCP quota = %+v, %v", got.out, got.err)
		}
		if refresh && (quota.Status != ActionQuotaFresh || len(quota.Windows) != 1 || quota.Windows[0].Window != "5h" || quota.Windows[0].RemainingPercent != 91) {
			t.Fatalf("refreshed Antigravity MCP windows = %+v", quota)
		}
	}
}
