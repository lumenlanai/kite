package relay

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
)

func TestFlowRunLifecycle(t *testing.T) {
	t.Run("definitions and previews", flowDefinitionsAndPreviews)
	t.Run("results of spending calls are recorded once and reconciled", testFlowSettle)
	t.Run("another process takes over without sending twice", flowTakeoverCases)
	t.Run("one run at a time, its pauses and its deadlines", flowSlotCases)
	t.Run("checks and holds without a database", flowWaitingStepCases)
	t.Run("who reads a run and who is told it changed", flowReadCases)
}

func testFlowSettle(t *testing.T) {
	requireMySQLDSN(t)
	app, router, _ := setupMCP(t)
	ctx := t.Context()
	const member = "user-alice"
	serveSignedAddonFixture(t, app, "official", "1.0.0", `,"reconcileTool":"finish","description":{"en":"Fixture","zh":"夹具"},
		"connect":{"site":{"id":"mosaic-site","name":{"en":"Mosaic"}},"methods":[{"id":"token","type":"secret","label":{"en":"Token"},"credentialType":"api_token",
		"fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
		"delivery":{"mode":"proxy","hosts":["mosaic.example"],"header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}}]}`, addonFixtureOptions{
		assets: map[string][]byte{"skills/mosaic/SKILL.md": []byte("# Fixture\n")}, category: "ops", protocol: "1.3", tools: `{
		"provision":{"risk":"cost","creates":["server"],"previewTool":"plan","reconcilable":true,"label":{"en":"Create"}},
		"plan":{"risk":"read","internal":true,"label":{"en":"Plan"}},
		"finish":{"risk":"read","internal":true,"label":{"en":"Reconcile"}}}`})
	installed := installOfficialFixture(t, router, "mosaic")
	added := relaytestHTTP(router, "alice").Request(http.MethodPost, "/v1/plugins/"+installed.InstallID+"/connection/secret",
		gin.H{"methodId": "token", "name": "flow", "fields": gin.H{"token": "flow-fixture"}})
	mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
	awaitAddonActive(t, app, installed.InstallID)
	service, err := app.mcp.store.getService(ctx, installed.ServiceID)
	mcpCheck.NoError(t, err)

	// The plugin: what provision and finish answer, and how often each was asked.
	var provision, finish gin.H
	var failed bool
	var broken string
	asked := map[string]int{}
	client := app.mcp.upstream.outbound.client
	prior := client.Transport
	client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var request struct {
			Method string
			Params struct{ Name string }
		}
		if err := json.Unmarshal(raw, &request); err != nil || request.Method != "tools/call" {
			req.Body = io.NopCloser(bytes.NewReader(raw))
			return prior.RoundTrip(req)
		}
		asked[request.Params.Name]++
		data, isError := provision, failed
		if request.Params.Name == "finish" {
			data, isError = finish, false
		}
		body, err := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1, "result": gin.H{"content": []gin.H{}, "structuredContent": data, "isError": isError}})
		switch {
		case broken == "timeout":
			return nil, http.ErrHandlerTimeout
		case broken == "disconnect":
			return nil, io.ErrUnexpectedEOF
		case broken == "garbled":
			body = body[:len(body)/2]
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)),
			Header: http.Header{"Content-Type": {"application/json"}}}, err
	})

	svc, tool, err := app.authorizeOpsTool(ctx, member, service.ID, "provision", true)
	mcpCheck.NoError(t, err)
	args := json.RawMessage(`{}`)
	definition := `{"steps":[{"id":"point","tool":{"args":{"ip":{"$from":"boot.publicIpAddress"},"note":{"$join":[{"$from":"boot.note"}]}}}}]}`
	run := func(id, state string) string {
		id = "fr_" + id
		now := mcpNow()
		for _, row := range []struct {
			sql  string
			args []any
		}{
			{"INSERT INTO app_flow_versions (flow_id,version,digest,definition,author,created_at_ms) VALUES (?,1,'d',?,'{}',?)", []any{id, definition, now}},
			{"INSERT INTO app_flow_runs (id,flow_id,version,owner,product_id,kind,plan,plan_digest,state,created_at_ms) VALUES (?,?,1,?,?,'environment','{}','d',?,?)",
				[]any{id, id, member, id, state, now}},
		} {
			_, err := app.opsCalls().db.ExecContext(ctx, row.sql, row.args...)
			mcpCheck.NoError(t, err)
		}
		return id
	}
	active := run("active", "running")
	insert := func(runID string, change func(*opsCall)) opsCall {
		call := newOpsCall(member, "", "", "flow", args)
		call.setTool(svc, tool, args)
		call.Status, call.FlowRunID, call.FlowEpoch, call.FlowSentAt = "running", runID, 1, mcpNow()
		mcpCheck.NoError(t, app.retainAddonOpsArguments(ctx, &call, svc, args))
		if change != nil {
			change(&call)
		}
		mcpCheck.NoError(t, insertOpsCall(ctx, app.opsCalls().db, call))
		_, err := app.opsCalls().db.ExecContext(ctx, `INSERT INTO app_flow_run_steps (run_id,step_group,step_id,state,call_id) VALUES (?,'steps','boot','running',?)
			ON DUPLICATE KEY UPDATE call_id=VALUES(call_id)`, runID, call.ID)
		mcpCheck.NoError(t, err)
		return call
	}
	send := func(call opsCall) {
		t.Helper()
		raw, callErr := app.runOpsTool(ctx, call, svc, tool, args, false)
		mcpCheck.NoError(t, app.settleFlowCall(ctx, call.ID, raw, callErr))
	}
	expect := func(call opsCall, status, code, created, output string) {
		t.Helper()
		got, err := app.opsCalls().get(ctx, call.ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, status+" "+code, got.Status+" "+got.Code)
		var haveCreated, haveOutput []byte
		mcpCheck.NoError(t, app.opsCalls().db.QueryRowContext(ctx, "SELECT flow_created,flow_output FROM ops_calls WHERE id=?", call.ID).Scan(&haveCreated, &haveOutput))
		for _, pair := range [][2]string{{created, string(haveCreated)}, {output, string(haveOutput)}} {
			if pair[0] == "" {
				mcpCheck.Equal(t, "", pair[1])
			} else {
				mcpCheck.JSONEq(t, pair[0], pair[1])
			}
		}
	}
	server := func(id string) gin.H { return gin.H{"kind": "server", "id": id} }
	const one, both = `[{"kind":"server","id":"a"}]`, `[{"kind":"server","id":"a"},{"kind":"server","id":"b"}]`

	// Only notCreated, or never leaving the relay, proves nothing was made.
	for _, how := range []string{"timeout", "disconnect", "garbled"} {
		broken, provision = how, gin.H{}
		call := insert(active, nil)
		send(call)
		expect(call, "unknown", "ops_outcome_unknown", "", "")
	}
	broken, failed, provision = "", true, gin.H{"code": "server_sold_out"}
	call := insert(active, nil)
	send(call)
	expect(call, "unknown", "ops_outcome_unknown", "", "")
	provision = gin.H{"code": "server_sold_out", "notCreated": true}
	call = insert(active, nil)
	send(call)
	expect(call, "failed", "server_sold_out", "", "")
	provision = gin.H{"code": "ops_outcome_unknown", "created": []gin.H{server("a")}}
	call = insert(active, nil)
	send(call)
	expect(call, "unknown", "ops_outcome_unknown", one, "")
	before := asked["provision"]
	call = insert(active, func(c *opsCall) { c.AddonVersion = "0.9.0" })
	send(call)
	expect(call, "failed", "ops_preview_stale", "", "")
	mcpCheck.Equal(t, before, asked["provision"])

	// A success without a result, or one that both denies and names a server,
	// proves nothing.
	failed, provision = false, nil
	call = insert(active, nil)
	send(call)
	expect(call, "unknown", "ops_outcome_unknown", "", "")
	provision = gin.H{"notCreated": true, "created": []gin.H{server("a")}}
	call = insert(active, nil)
	send(call)
	expect(call, "unknown", "ops_outcome_unknown", one, "")

	// The normal return first: a late reconciliation only adds what it made.
	provision = gin.H{"publicIpAddress": "192.0.2.1", "created": []gin.H{server("a")}}
	call = insert(active, nil)
	send(call)
	finish = gin.H{"status": "failed", "notCreated": true, "result": gin.H{"created": []gin.H{server("a"), server("b")}}}
	stale := call
	stale.Status = "unknown"
	app.reconcileAddonCall(ctx, svc, stale)
	expect(call, "succeeded", "", both, `{"publicIpAddress":"192.0.2.1"}`)

	// A value too long for later steps fails the step and keeps what was made.
	provision = gin.H{"note": strings.Repeat("n", flowOutputMaxBytes), "created": []gin.H{server("a")}}
	call = insert(active, nil)
	send(call)
	expect(call, "succeeded", flowOutputTooLarge, one, "")

	// The sweep: only a flow call sent two minutes ago turns unknown, and then
	// reconciliation comes first and the normal return late.
	old := time.Now().Add(-10 * time.Minute).UnixMilli()
	waiting := insert(active, func(c *opsCall) { c.Status, c.FlowSentAt, c.IdemKey = "confirmed", 0, c.ID })
	provision = gin.H{"summary": gin.H{"en": "Create"}, "quote": gin.H{"per": "hour"}}
	asking := newOpsCall(member, "", "", "external", args)
	asking.setTool(svc, tool, args)
	asking, _, err = app.openOpsCall(ctx, asking, svc, tool, args, "", "")
	mcpCheck.NoError(t, err)
	mcpCheck.NotEqual(t, waiting.ID, asking.ID) // never joined to the run's call
	fresh := insert(active, func(c *opsCall) { c.CreatedAt = old })
	plain := insert(active, func(c *opsCall) { c.Via, c.Status, c.CreatedAt = "web", "confirmed", old })
	silent := insert(active, func(c *opsCall) { c.FlowSentAt, c.CreatedAt = old, old })
	finish = gin.H{"status": "unknown", "result": gin.H{"created": []gin.H{server("a")}}}
	app.sweepOpsCalls(ctx, time.Now())
	expect(waiting, "confirmed", "", "", "")
	expect(fresh, "running", "", "", "")
	expect(plain, "unknown", "ops_outcome_unknown", "", "")
	expect(silent, "unknown", "ops_outcome_unknown", one, "")
	finish = gin.H{"status": "succeeded", "result": gin.H{"releaseAt": "2030-01-02T03:04:00Z", "created": []gin.H{server("b")}}}
	app.sweepOpsCalls(ctx, time.Now())
	const released = `{"releaseAt":"2030-01-02T03:04:00Z"}`
	expect(silent, "succeeded", "", both, released)
	mcpCheck.NoError(t, app.settleFlowCall(ctx, silent.ID, nil, http.ErrHandlerTimeout))
	expect(silent, "succeeded", "", both, released)

	// Past the hour, a run that has not ended is still reconciled; an ended one
	// is not and loses its arguments.
	aged := func(c *opsCall) { c.Status, c.FinishedAt = "unknown", time.Now().Add(-2*time.Hour).UnixMilli() }
	open := insert(active, aged)
	ended := insert(run("ended", "stopped"), aged)
	finish = gin.H{"status": "unknown"}
	app.sweepOpsCalls(ctx, time.Now())
	for call, kept := range map[string]bool{open.ID: true, ended.ID: false} {
		got, err := app.opsCalls().get(ctx, call)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, kept, len(got.ArgsCT) != 0, call)
	}
	finish = gin.H{"status": "succeeded"}
	app.sweepOpsCalls(ctx, time.Now())
	expect(open, "succeeded", "", "", "")
	expect(ended, "unknown", "", "", "")

	// An answer that could not be written keeps the arguments for the next round.
	late := insert(active, func(c *opsCall) { c.Status, c.FinishedAt = "succeeded", mcpNow() })
	_, err = app.opsCalls().db.ExecContext(ctx, "CREATE TRIGGER flow_refuse BEFORE UPDATE ON ops_calls FOR EACH ROW BEGIN IF OLD.id='"+
		late.ID+"' AND NEW.flow_created IS NOT NULL THEN SIGNAL SQLSTATE '45000'; END IF; END")
	mcpCheck.NoError(t, err)
	finish = gin.H{"status": "succeeded", "result": gin.H{"created": []gin.H{server("a")}}}
	for _, written := range []bool{false, true} {
		app.reconcileAddonCall(ctx, svc, late)
		got, err := app.opsCalls().get(ctx, late.ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, !written, len(got.ArgsCT) != 0)
		_, err = app.opsCalls().db.ExecContext(ctx, "DROP TRIGGER IF EXISTS flow_refuse")
		mcpCheck.NoError(t, err)
	}
	expect(late, "succeeded", "", one, "")

	flowFinishCases(t, app, &flowVendor{app: app, svc: svc, tool: tool}, func(unread bool) {
		finish, broken = gin.H{"status": "unknown", "notCreated": !unread}, ""
	})
}
