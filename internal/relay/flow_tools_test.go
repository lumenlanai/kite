package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/flows"
	"github.com/lumenlanai/kite/relay/relaytest"
	"github.com/lumenlanai/kite/wire"
)

// A confirmed run sends only what was confirmed: inside the limits, and
// deleting nothing it did not make.
func TestFlowPreapproval(t *testing.T) {
	app, router, _ := setupMCP(t)
	ctx := t.Context()
	t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
	clock := &flowTestClock{}
	clock.use(app)
	tools := strings.Replace(flowDefinitionTools, `["server"]`, `["server","disk","ip","security_group"]`, 1)
	serve := func(version string) {
		serveSignedAddonFixture(t, app, "official", version, flowDefinitionConnect, addonFixtureOptions{category: "ops", protocol: "1.3",
			tools: tools, assets: map[string][]byte{"skills/mosaic/SKILL.md": []byte("# Mosaic\n")}})
	}
	serve("1.0.0")
	web := relaytestHTTP(router, "alice")
	post := func(path string, body, into any) {
		t.Helper()
		reply := web.Request(http.MethodPost, path, body)
		mcpCheck.Equal(t, http.StatusOK, reply.Code, path, reply.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), into))
	}
	var connection struct{ ServiceID string }
	post("/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "mosaic", Scope: "user", IdempotencyKey: "approved",
		Fields: map[string]string{"token": "flow-fixture"}}), &connection)
	service, err := app.mcp.store.getService(ctx, connection.ServiceID)
	mcpCheck.NoError(t, err)
	awaitAddonActive(t, app, service.AddonInstallID)

	hourly, disk, deletes := int64(20), "0.097", ""
	var sent []string
	var bootError, attached string
	var onBoot func()
	saved, version := 0, 0
	vendor := func(tool string, args gin.H, request []byte) any {
		data := gin.H{}
		switch tool {
		case "plan":
			data = flowTestQuote(hourly, disk, time.UnixMilli(app.flowNow()))
			data["lines"] = []wire.LocalText{{EN: "disk " + disk}}
		case "plan_drop":
			data = gin.H{"summary": wire.LocalText{EN: "Release"}, "deletes": json.RawMessage(deletes), "attached": attached, "deleteGroups": slices.DeleteFunc([]string{"sg-old"}, func(id string) bool { return !strings.Contains(deletes, id) })}
		case "report":
			data = gin.H{"created": []flowCreated{{Kind: "server", ID: "i-old"}}}
		case "boot":
			sent = append(sent, "boot")
			data = gin.H{"id": "i-1", "releaseAt": args["autoReleaseAt"], "created": []flowCreated{{"server", "i-1"}, {"disk", "d-1"}}}
			if onBoot != nil {
				onBoot()
			}
			if bootError != "" {
				return flowTestReply{said: bootError, isError: true}
			}
		case "drop":
			sent = append(sent, "drop")
			mcpCheck.NotContains(t, string(request), "sg-old")
		}
		return data
	}
	flowTestVendor(app, vendor)

	const (
		boot   = `{"id":"%s","label":{"zh":"开机","en":"Boot"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"boot","args":{"autoReleaseAt":{"$releaseAt":true}},"cap":{"amountMinor":500,"currency":"CNY"},"maxMinutes":180}}`
		drop   = `{"id":"%s","label":{"zh":"删除","en":"Delete"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"drop","args":{"id":{"$from":"boot.id"}},"deletes":{"kinds":[%s],"max":8}}}`
		report = `{"id":"report","label":{"zh":"查看","en":"Report"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"report"}}`
		all    = `"server","disk","ip","snapshot","security_group"`
	)
	first, remove := fmt.Sprintf(boot, "boot"), fmt.Sprintf(drop, "drop", all)
	// start saves a flow of its own product, so no run waits for another.
	save := func(steps ...string) string {
		saved++
		var def wire.FlowDefinition
		mcpCheck.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"schema":1,"product":{"id":"p%d","name":"P"},"kind":"release",
			"limits":{"cost":{"amountMinor":700,"currency":"CNY"},"minutes":240},"steps":[%s],"always":[%s]}`,
			saved, strings.Join(steps, ","), fmt.Sprintf(drop, "sweep", all)), &def))
		var version wire.FlowVersion
		post("/v1/flows", wire.SaveFlow{App: "release", Name: fmt.Sprint("flow ", saved), Definition: def}, &version)
		return version.FlowID
	}
	preview := func(flow string) string {
		var plan wire.FlowPlan
		post("/v1/flows/"+flow+"/preview", wire.RunInput{}, &plan)
		mcpCheck.True(t, len(plan.Blockers) == 0, plan.Blockers)
		return plan.PlanDigest
	}
	start := func(steps ...string) string {
		hourly, disk, deletes, attached, bootError, sent, onBoot = 20, "0.097", `[{"kind":"server","name":"new","id":"i-1"}]`, "", "", nil, nil
		flow := save(steps...)
		digest := preview(flow)
		var run wire.FlowRun
		post("/v1/flow-runs", wire.RequestRun{FlowID: flow, PlanDigest: digest, IdempotencyKey: flow}, &run)
		_, err := app.decideFlowRun(ctx, "user-alice", run.RunID, digest, true)
		mcpCheck.NoError(t, err)
		return run.RunID
	}
	drive := func(id string) (flowRun, []flowRunStep) {
		for range 4 {
			flowTickOnce(t, app)
			clock.pass(6 * time.Second)
		}
		return flowTestRead(t, app, id)
	}
	stops := func(name, id, step, code string, want ...string) {
		t.Helper()
		run, steps := drive(id)
		mcpCheck.Equal(t, []string{wire.FlowRunPaused, code}, []string{run.State, run.Code}, name)
		mcpCheck.Equal(t, wire.FlowStepPending, flowTestRow(steps, step).State, name)
		mcpCheck.Equal(t, want, sent, name)
	}

	control := func(id, action string) {
		t.Helper()
		run, _ := flowTestRead(t, app, id)
		post("/v1/flow-runs/"+id+"/control", wire.FlowControl{Action: action, ExpectedRev: run.Rev}, &gin.H{})
	}
	// A confirmation stays good while only time and the wording of a price move.
	steady := save(first, remove)
	digest := preview(steady)
	clock.pass(3 * time.Minute)
	disk = "0.0969"
	mcpCheck.Equal(t, digest, preview(steady))
	hourly = 30
	mcpCheck.True(t, digest != preview(steady), "a dearer quote is asked about again")

	// What was made goes, with what hangs on it; a reused group stays.
	id := start(first, remove)
	deletes = `[{"kind":"server","name":"new","id":"i-1"},{"kind":"disk","name":"sys","id":"d-1"},
		{"kind":"ip","name":"public","id":"192.0.2.9","parentId":"i-1"},{"kind":"snapshot","name":"auto","id":"s-1","parentId":"d-1","auto":true},
		{"kind":"security_group","name":"reused","id":"sg-old"}]`
	_, steps := drive(id)
	mcpCheck.Equal(t, wire.FlowStepDone, flowTestRow(steps, "drop").State)
	mcpCheck.Equal(t, []string{"boot", "drop", "drop"}, sent) // the second is the cleanup's
	removed, err := app.opsCalls().get(ctx, flowTestRow(steps, "drop").CallID)
	mcpCheck.NoError(t, err)
	var shown opsStoredPreview
	mcpCheck.NoError(t, json.Unmarshal(removed.Preview, &shown))
	mcpCheck.True(t, len(shown.Deletes) == 4 && len(shown.KeepsFree) == 1 && shown.KeepsFree[0].ID == "sg-old", shown.OpsPreview)

	id = start(first, remove)
	hourly = 40 // a fifth over the quote is what the card allowed
	drive(id)
	mcpCheck.Equal(t, []string{"boot", "drop", "drop"}, sent)
	id = start(first, remove)
	hourly = 42
	stops("dearer than the card", id, "boot", wire.FlowReasonOverBudget)
	id = start(first, remove)
	disk = "0"
	stops("no price", id, "boot", wire.FlowReasonPriceUnknown)
	id = start(first, fmt.Sprintf(boot, "again"), remove)
	onBoot = func() { hourly = 40 } // within the step's own limit
	stops("two steps over the total", id, "again", wire.FlowReasonOverBudget, "boot")

	mine := `{"kind":"server","name":"new","id":"i-1"},`
	reused := mine + `{"kind":"security_group","name":"reused","id":"sg-old"}`
	for name, c := range map[string]struct{ steps, listed, attached string }{
		"an old machine":                    {listed: `{"kind":"server","name":"old","id":"i-old"}`},
		"one old disk too":                  {listed: mine + `{"kind":"disk","name":"sys","id":"d-1"},{"kind":"disk","name":"old","id":"d-old"}`},
		"no id":                             {listed: mine + `{"kind":"disk","name":"sys"}`},
		"an address of another one":         {listed: mine + `{"kind":"ip","name":"public","id":"192.0.2.9","parentId":"i-old"}`},
		"a manual snapshot":                 {listed: mine + `{"kind":"snapshot","name":"kept","id":"s-1","parentId":"d-1"}`},
		"a kind the flow does not name":     {steps: `"server"`, listed: mine + `{"kind":"disk","name":"sys","id":"d-1"}`},
		"a kept group named twice":          {listed: reused, attached: "sg-old"},
		"a reading tool claiming a machine": {steps: report, listed: `{"kind":"server","name":"old","id":"i-old"}`},
	} {
		steps := []string{first, remove}
		switch {
		case c.steps == report:
			steps = []string{first, report, remove}
		case c.steps != "":
			steps[1] = fmt.Sprintf(drop, "drop", c.steps)
		}
		id = start(steps...)
		deletes, attached = "["+c.listed+"]", c.attached
		stops(name, id, "drop", wire.FlowReasonTargetNotOwned, "boot")
	}

	// What a tool says went wrong is in the run's log, without its secrets.
	id = start(first, remove)
	bootError = "quota exceeded, key ghp_CANARY0123456789abcdefghijklmnopqrstuv"
	drive(id)
	var logged string
	mcpCheck.NoError(t, app.sqlDB().QueryRowContext(ctx, "SELECT text FROM app_flow_run_events WHERE run_id=? AND level='output'", id).Scan(&logged))
	mcpCheck.True(t, strings.Contains(logged, "quota exceeded") && !strings.Contains(logged, "CANARY"), logged)

	// Stopping takes back what was made, through the same checks.
	id = start(first, remove)
	onBoot = func() { control(id, wire.FlowActionPause) }
	drive(id)
	control(id, wire.FlowActionStop)
	_, steps = drive(id)
	mcpCheck.Equal(t, wire.FlowStepDone, flowTestRow(steps, "sweep").State)
	mcpCheck.Equal(t, []string{"boot", "drop"}, sent)

	// A plugin updated since the confirmation: the step gets a card of its own.
	upgrade := func() {
		version++
		next := fmt.Sprintf("1.%d.0", version)
		serve(next)
		flowTestVendor(app, vendor) // serving a release replaces the transport
		var view wire.PluginView
		path := "/v1/plugins/" + service.AddonInstallID
		post(path+":check-update", gin.H{}, &view)
		post(path+":upgrade", gin.H{"version": next, "previewHash": view.AvailablePreviewHash}, &view)
		awaitAddonActive(t, app, service.AddonInstallID)
		for range 100 { // the new release may still be taking over
			install, err := app.addons.getInstall(ctx, service.AddonInstallID)
			mcpCheck.NoError(t, err)
			if install.Version == next && install.State == "active" {
				return
			}
			time.Sleep(100 * time.Millisecond)
		}
		t.Fatalf("plugin %s did not take over", next)
	}
	card := func(id, step string) (opsCall, string) {
		t.Helper()
		run, steps := drive(id)
		mcpCheck.Equal(t, []string{wire.FlowRunPaused, wire.FlowReasonPluginChanged}, []string{run.State, run.Code})
		call, err := app.opsCalls().get(ctx, flowTestRow(steps, step).CallID)
		mcpCheck.NoError(t, err)
		mcpCheck.Equal(t, "awaiting_confirmation", call.Status)
		cards, err := app.opsCalls().listDecisions(ctx, call.ID)
		mcpCheck.NoError(t, err)
		mcpCheck.Len(t, cards, 1)
		return call, cards[0]
	}
	confirm := func(call opsCall) int {
		return web.Request(http.MethodPost, "/v1/ops/calls/"+call.ID+"/confirm", gin.H{"previewHash": call.PreviewHash}).Code
	}
	asking := func() (string, opsCall, string) {
		t.Helper()
		id := start(first, remove)
		upgrade()
		call, decision := card(id, "boot")
		return id, call, decision
	}

	id, asked, _ := asking()
	mcpCheck.Len(t, sent, 0)
	mcpCheck.Equal(t, http.StatusOK, confirm(asked))
	mcpCheck.Len(t, sent, 0)    // answering only records consent
	asked, _ = card(id, "drop") // the engine sends the first, once, and asks about the next
	mcpCheck.Equal(t, http.StatusOK, confirm(asked))
	deletes = "[" + mine + `{"kind":"disk","name":"sys","id":"d-1"}]`
	stops("one more deletion than the card showed", id, "drop", wire.FlowReasonTargetNotOwned, "boot")
	deletes = "[" + strings.TrimSuffix(mine, ",") + "]"
	control(id, wire.FlowActionResume)
	asked, _ = card(id, "drop")
	mcpCheck.Equal(t, http.StatusOK, confirm(asked))
	drive(id)
	mcpCheck.Equal(t, []string{"boot", "drop"}, sent, "each sent once")

	id, _, decision := asking()
	post("/v1/decisions/"+decision+"/answer", gin.H{"answer": "confirm"}, &gin.H{})
	hourly = 40
	stops("dearer after consent", id, "boot", wire.FlowReasonOverBudget)

	// A card nobody answered in time is heard of at once, like a refusal.
	id, asked, _ = asking()
	_, err = app.sqlDB().ExecContext(ctx, "UPDATE ops_calls SET expires_at_ms=1 WHERE id=?", asked.ID)
	mcpCheck.NoError(t, err)
	app.sweepOpsCalls(ctx, time.Now())
	run, _ := drive(id)
	mcpCheck.Equal(t, []string{wire.FlowRunPaused, wire.FlowReasonStepFailed}, []string{run.State, run.Code}, "an expired card")
	mcpCheck.Len(t, sent, 0)

	id, asked, _ = asking()
	control(id, wire.FlowActionStop)
	mcpCheck.True(t, confirm(asked) != http.StatusOK, "the card of a stopped run is void")
	drive(id)
	mcpCheck.Len(t, sent, 0)

	id, _, decision = asking()
	post("/v1/decisions/"+decision+"/answer", gin.H{"answer": "confirm"}, &gin.H{})
	control(id, wire.FlowActionStop)
	drive(id)
	mcpCheck.Len(t, sent, 0) // stopped after consent

	hourly, disk, deletes, attached, onBoot = 20, "0.097", `[{"kind":"server","name":"new","id":"i-1"}]`, "", nil

	// A release an agent may be allowed to start on its own.
	definition := func(product, region, extra string) wire.FlowDefinition {
		var def wire.FlowDefinition
		mcpCheck.NoError(t, json.Unmarshal(fmt.Appendf(nil, `{"schema":1,"product":{"id":"%s","name":"G"},"kind":"release",
			"inputs":[{"id":"version","label":{"zh":"版本","en":"Version"},"role":"version"},{"id":"region","label":{"zh":"地域","en":"Region"}}],
			"limits":{"cost":{"amountMinor":700,"currency":"CNY"},"minutes":240},"steps":[%s%s],
			"undo":[{"id":"back","label":{"zh":"退回","en":"Back"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"change","args":{"to":"%s"}}}],
			"always":[%s]}`, product, first, extra, region, fmt.Sprintf(drop, "sweep", all)), &def))
		return def
	}
	var saving wire.FlowVersion
	post("/v1/flows", wire.SaveFlow{App: "release", Name: "granted", Definition: definition("granted", "old", "")}, &saving)
	flow := saving.FlowID
	requests := 0
	agent := flows.Caller{Kind: flows.CallerAgent, Owner: "user-alice"}
	input := func(flow, version, region string) wire.RequestRun {
		requests++
		inputs := map[string]string{"version": version, "region": region}
		var plan wire.FlowPlan
		post("/v1/flows/"+flow+"/preview", wire.RunInput{Inputs: inputs}, &plan)
		mcpCheck.True(t, len(plan.Blockers) == 0, version, flow, clock.ms.Load(), plan.Blockers)
		return wire.RequestRun{FlowID: flow, Inputs: inputs, PlanDigest: plan.PlanDigest, IdempotencyKey: fmt.Sprint("request-", requests)}
	}
	ask := func(in wire.RequestRun) wire.FlowRun {
		t.Helper()
		run, err := app.flowRequest(ctx, agent, in)
		mcpCheck.NoError(t, err)
		run, err = app.flowReadRun(ctx, agent, run.RunID, true)
		mcpCheck.NoError(t, err)
		return run
	}
	decide := func(run wire.FlowRun, approve bool) {
		t.Helper()
		row, _ := flowTestRead(t, app, run.RunID)
		post("/v1/flow-runs/"+run.RunID+"/decide", wire.FlowDecision{PlanDigest: row.PlanDigest, Approve: approve}, &gin.H{})
	}
	finish := func(id string) { // leaves the product free for the next request
		t.Helper()
		run, _ := flowTestRead(t, app, id)
		if run.State != wire.FlowRunSucceeded {
			control(id, wire.FlowActionStop)
			drive(id)
		}
	}
	base := ask(input(flow, "1.0.0", "east"))
	mcpCheck.Equal(t, wire.FlowRunAwaitingApproval, base.State)
	card1 := flowTestCard(t, app, base.RunID, wire.FlowCardRun)
	mcpCheck.Equal(t, decisionPending, card1.Status)
	var shownCard wire.FlowRunCard
	mcpCheck.NoError(t, json.Unmarshal([]byte(card1.Context), &shownCard))
	var listedSteps []string
	for _, step := range shownCard.Steps {
		listedSteps = append(listedSteps, step.StepID)
	}
	mcpCheck.Equal(t, []string{"boot", "back", "sweep"}, listedSteps)
	mcpCheck.Contains(t, web.Request(http.MethodGet, "/v1/decisions?kind=flow_run", nil).Body.String(), card1.ID)

	// Only the user's own web session answers it or makes a grant.
	bearer := relaytestHTTP(router, web.AgentBearer(t, "flow agent", "machines.read", "sessions.write", "review.request"))
	grants := func(c relaytest.Client, body wire.FlowGrantRequest) (int, wire.FlowGrant, wire.FlowErrorResponse) {
		app.opPassword.Grant("user-alice")
		reply := c.Request(http.MethodPost, "/v1/flow-grants", body)
		var grant wire.FlowGrant
		var refused wire.FlowErrorResponse
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &grant))
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &refused))
		return reply.Code, grant, refused
	}
	useTestWebAuthn(app, managementWebIdentity{})
	app.delegatedPolicy = managementDelegatedPolicy{}
	terms := wire.FlowGrantRequest{RunID: base.RunID, Versions: "1.*", MaxRuns: 3, Cap: wire.Money{AmountMinor: 400, Currency: "CNY"}, Days: 7}
	for name, other := range map[string]relaytest.Client{"agent": bearer, "delegated": relaytestHTTP(router, "delegated-alice")} {
		reply := other.Request(http.MethodPost, "/v1/flow-runs/"+base.RunID+"/decide", wire.FlowDecision{PlanDigest: base.Plan.PlanDigest, Approve: true})
		mcpCheck.True(t, reply.Code >= 400, name, reply.Body.String())
		code, _, _ := grants(other, terms)
		mcpCheck.True(t, code >= 400, name)
	}
	app.delegatedPolicy = nil
	for _, path := range []string{"/answer", "/dismiss"} {
		reply := web.Request(http.MethodPost, "/v1/decisions/"+card1.ID+path, gin.H{"answer": "confirm"})
		mcpCheck.Equal(t, http.StatusConflict, reply.Code, reply.Body.String())
	}
	held, _ := flowTestRead(t, app, base.RunID)
	mcpCheck.Equal(t, wire.FlowRunAwaitingApproval, held.State)
	_, _, refusedGrant := grants(web, terms)
	mcpCheck.Equal(t, wire.FlowErrGrantUnavailable, refusedGrant.Code, "not confirmed yet")
	decide(base, true)
	mcpCheck.Equal(t, decisionAnswered, flowTestCard(t, app, base.RunID, wire.FlowCardRun).Status)
	drive(base.RunID)
	done, _ := flowTestRead(t, app, base.RunID)
	mcpCheck.Equal(t, wire.FlowRunSucceeded, done.State)

	code, grant, _ := grants(web, terms)
	mcpCheck.Equal(t, http.StatusOK, code)
	used := func() (n int) {
		mcpCheck.NoError(t, app.sqlDB().QueryRowContext(ctx, "SELECT used_runs FROM app_flow_grants WHERE id=?", grant.GrantID).Scan(&n))
		return n
	}
	askedAgain := func(name string, in wire.RequestRun) {
		t.Helper()
		run := ask(in)
		mcpCheck.Equal(t, wire.FlowRunAwaitingApproval, run.State, name)
		decide(run, false)
	}
	askedAgain("another input", input(flow, "1.1.0", "west"))
	askedAgain("a version outside the range", input(flow, "2.0.0", "east"))
	hourly = 45 // within the step's limit, over the grant's
	askedAgain("dearer than the grant", input(flow, "1.1.0", "east"))
	hourly = 20
	in := input(flow, "1.1.0", "east")
	var plan wire.FlowPlan
	post("/v1/flows/"+flow+"/preview", wire.RunInput{Inputs: in.Inputs}, &plan)
	mcpCheck.True(t, plan.GrantMatched, "the preview says the grant covers it")
	started := ask(in)
	row, _ := flowTestRead(t, app, started.RunID)
	mcpCheck.Equal(t, []string{wire.FlowRunRunning, "user-alice"}, []string{started.State, row.ConfirmedBy})
	mcpCheck.Equal(t, started.RunID, ask(in).RunID)
	mcpCheck.Equal(t, 1, used(), "a repeated request takes no second use")
	finish(started.RunID)
	askedAgain("the same version again", input(flow, "1.1.0", "east"))

	// Two requests for the last use start one run. The count is read under the
	// grant's lock, so a use being taken elsewhere is waited for.
	_, err = app.sqlDB().ExecContext(ctx, "UPDATE app_flow_grants SET used_runs=2 WHERE id=?", grant.GrantID)
	mcpCheck.NoError(t, err)
	last := input(flow, "1.2.0", "east")
	taken, err := app.sqlDB().BeginTx(ctx, nil)
	mcpCheck.NoError(t, err)
	_, err = taken.ExecContext(ctx, "UPDATE app_flow_grants SET used_runs=3 WHERE id=?", grant.GrantID)
	mcpCheck.NoError(t, err)
	reply := make(chan wire.FlowRun, 1)
	go func() {
		run, err := app.flowRequest(ctx, agent, last)
		mcpCheck.NoError(t, err)
		reply <- run
	}()
	time.Sleep(time.Second)
	mcpCheck.NoError(t, taken.Commit())
	late := <-reply
	mcpCheck.Equal(t, wire.FlowRunAwaitingApproval, late.State)
	decide(late, false)
	_, err = app.sqlDB().ExecContext(ctx, "UPDATE app_flow_grants SET used_runs=2 WHERE id=?", grant.GrantID)
	mcpCheck.NoError(t, err)
	var both []wire.RequestRun
	for _, product := range []string{"twin-a", "twin-b"} {
		both = append(both, input(flow, "1."+product, "east"))
	}
	var wg sync.WaitGroup
	for _, in := range both {
		wg.Go(func() { _, _ = app.flowRequest(ctx, agent, in) }) // one may find the slot taken
	}
	wg.Wait()
	mcpCheck.Equal(t, 3, used())
	var running int
	mcpCheck.NoError(t, app.sqlDB().QueryRowContext(ctx, "SELECT COUNT(*) FROM app_flow_runs WHERE grant_id=? AND state=?", grant.GrantID, wire.FlowRunRunning).Scan(&running))
	mcpCheck.Equal(t, 1, running)
	var active string
	mcpCheck.NoError(t, app.sqlDB().QueryRowContext(ctx, "SELECT id FROM app_flow_runs WHERE grant_id=? AND state=?", grant.GrantID, wire.FlowRunRunning).Scan(&active))

	// Taking it back stops nothing that started, and starts nothing more.
	state := func() string {
		t.Helper()
		var list wire.FlowGrantList
		mcpCheck.NoError(t, json.Unmarshal(web.Request(http.MethodGet, "/v1/flow-grants?flowId="+flow, nil).Body.Bytes(), &list))
		mcpCheck.Len(t, list.Grants, 1)
		return list.Grants[0].State
	}
	mcpCheck.Equal(t, "used_up", state())
	_, err = app.sqlDB().ExecContext(ctx, "UPDATE app_flow_grants SET used_runs=1 WHERE id=?", grant.GrantID)
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "active", state())
	mcpCheck.Equal(t, http.StatusOK, web.Request(http.MethodDelete, "/v1/flow-grants?grantId="+grant.GrantID, nil).Code)
	mcpCheck.Equal(t, "revoked", state())
	still, _ := flowTestRead(t, app, active)
	mcpCheck.Equal(t, wire.FlowRunRunning, still.State)
	finish(active)
	askedAgain("revoked", input(flow, "1.3.0", "east"))

	// An expired grant, a newer flow and an updated plugin all ask again.
	_, grant, _ = grants(web, terms)
	clock.pass(7 * 24 * time.Hour)
	askedAgain("expired", input(flow, "1.3.0", "east"))
	_, grant, _ = grants(web, terms)
	post("/v1/flows", wire.SaveFlow{FlowID: flow, BaseVersion: 1, App: "release", Name: "granted", Definition: definition("granted", "older", "")}, &saving)
	askedAgain("a newer flow", input(flow, "1.3.0", "east"))
	_, _, refusedGrant = grants(web, terms)
	mcpCheck.Equal(t, wire.FlowErrGrantUnavailable, refusedGrant.Code, "the run is of an older flow")
	again := ask(input(flow, "1.3.0", "east"))
	decide(again, true)
	drive(again.RunID)
	terms.RunID = again.RunID
	// A range ends at a "." or "-", and only plainly written versions fall in it.
	terms.Versions = "0.5*"
	_, _, refusedGrant = grants(web, terms)
	mcpCheck.Equal(t, wire.FlowErrInvalid, refusedGrant.Code)
	terms.Versions, terms.MaxRuns, terms.Cap.AmountMinor = "0.54.*", 5, 350
	code, _, _ = grants(web, terms)
	mcpCheck.Equal(t, http.StatusOK, code)
	for _, version := range []string{"0.54.0", "0.54.1-rc1"} {
		run := ask(input(flow, version, "east"))
		// The total shown is the one the run is held to, here the grant's.
		mcpCheck.Equal(t, []any{wire.FlowRunRunning, int64(350)}, []any{run.State, run.Plan.Cap.Total.AmountMinor}, version)
		finish(run.RunID)
	}
	for _, version := range []string{"v0.54.0", "0.54.0-RC1", "0.54.0 ", "0.54.0+1"} {
		askedAgain(version, input(flow, version, "east"))
	}
	upgrade()
	askedAgain("an updated plugin", input(flow, "1.4.0", "east"))

	// A run that was confirmed and then overtaken does not start.
	waiting := ask(input(flow, "1.5.0", "east"))
	upgrade()
	stale := web.Request(http.MethodPost, "/v1/flow-runs/"+waiting.RunID+"/decide", wire.FlowDecision{PlanDigest: waiting.Plan.PlanDigest, Approve: true})
	mcpCheck.Contains(t, stale.Body.String(), wire.FlowErrPlanStale)

	// A step that spends or changes something has to be on the card.
	planner := app.flow.planner
	unlisted := input(flow, "1.6.0", "east")
	app.flow.planner = func(ctx context.Context, owner string, in wire.RunInput) (flowFrozen, error) {
		frozen, err := planner(ctx, owner, in)
		frozen.Plan.Asks = frozen.Plan.Asks[1:]
		return frozen, err
	}
	_, err = app.flowRequest(ctx, agent, unlisted)
	mcpCheck.Contains(t, fmt.Sprint(err), wire.FlowErrInvalid)
	app.flow.planner = planner

	// A flow that deletes something it did not make is always asked about.
	var fixed wire.FlowVersion
	post("/v1/flows", wire.SaveFlow{App: "release", Name: "fixed", Definition: definition("fixed", "old",
		`,{"id":"gone","label":{"zh":"删旧机","en":"Delete old"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"drop","args":{"id":"i-old"},"deletes":{"kinds":["server"],"max":1}}}`)}, &fixed)
	old := ask(input(fixed.FlowID, "1.0.0", "east"))
	decide(old, true)
	_, err = app.sqlDB().ExecContext(ctx, "UPDATE app_flow_runs SET state=? WHERE id=?", wire.FlowRunSucceeded, old.RunID)
	mcpCheck.NoError(t, err)
	terms.RunID = old.RunID
	_, _, refusedGrant = grants(web, terms)
	mcpCheck.Equal(t, []string{wire.FlowErrGrantUnavailable, "fixed_delete"}, []string{refusedGrant.Code, refusedGrant.Reason})

	// A timed step whose tool no longer counts as spending is not sent at all.
	id = start(first, remove)
	tools = strings.Replace(tools, `"boot":{"risk":"cost"`, `"boot":{"risk":"write"`, 1)
	upgrade()
	stops("no longer a spending tool", id, "boot", wire.FlowReasonPluginChanged)
}
