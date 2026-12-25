package relay

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

const flowPreapprovalTools = `{
	"boot":{"risk":"cost","role":"create_server","previewTool":"plan","creates":["server","disk","ip","security_group"],"label":{"en":"Create"}},
	"drop":{"risk":"delete","role":"release_server","previewTool":"plan_drop","label":{"en":"Delete"}},
	"plan":{"risk":"read","internal":true,"label":{"en":"Plan"}},
	"plan_drop":{"risk":"read","internal":true,"label":{"en":"Plan delete"}},
	"report":{"risk":"read","label":{"en":"Report"}}}`

// A confirmed run sends only what was confirmed: inside the limits, and
// deleting nothing it did not make.
func TestFlowPreapproval(t *testing.T) {
	app, router, _ := setupMCP(t)
	ctx := t.Context()
	t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
	clock := &flowTestClock{}
	clock.use(app)
	tools := flowPreapprovalTools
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
	post("/v1/ops/connections", opsConnectionInput{CatalogID: "mosaic", Scope: "user", IdempotencyKey: "approved",
		Fields: map[string]string{"token": "flow-fixture"}}, &connection)
	service, err := app.mcp.store.getService(ctx, connection.ServiceID)
	mcpCheck.NoError(t, err)
	awaitAddonActive(t, app, service.AddonInstallID)

	hourly, disk, deletes := int64(20), "0.097", ""
	var sent []string
	var bootError, attached string
	var onBoot func()
	saved, version := 0, 0
	vendor := func(tool string, request []byte) any {
		data := gin.H{}
		switch tool {
		case "plan":
			data = gin.H{"summary": wire.LocalText{EN: "One server"}, "lines": []wire.LocalText{{EN: "disk " + disk}},
				"quote": wire.OpsQuote{Per: "hour", MaxPerHour: &wire.Money{AmountMinor: hourly, Currency: "CNY"},
					VendorTime: time.UnixMilli(app.flowNow()).UTC().Format(time.RFC3339),
					Traffic:    &wire.OpsQuoteTraffic{UnitPerGB: wire.Money{AmountMinor: 50, Currency: "CNY"}, BandwidthMbps: 3}},
				"serverQuote": gin.H{"prices": gin.H{"currency": "CNY", "diskPerHour": json.Number(disk)}}}
		case "plan_drop":
			data = gin.H{"summary": wire.LocalText{EN: "Release"}, "deletes": json.RawMessage(deletes), "attached": attached, "deleteGroups": slices.DeleteFunc([]string{"sg-old"}, func(id string) bool { return !strings.Contains(deletes, id) })}
		case "report":
			data = gin.H{"created": []flowCreated{{Kind: "server", ID: "i-old"}}}
		case "boot":
			sent = append(sent, "boot")
			var asked struct {
				Params struct {
					Arguments struct{ AutoReleaseAt string }
				}
			}
			mcpCheck.NoError(t, json.Unmarshal(request, &asked))
			data = gin.H{"id": "i-1", "releaseAt": asked.Params.Arguments.AutoReleaseAt, "created": []flowCreated{{"server", "i-1"}, {"disk", "d-1"}}}
			if onBoot != nil {
				onBoot()
			}
			if bootError != "" {
				return bootError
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
			"limits":{"cost":{"amountMinor":1000,"currency":"CNY"},"minutes":240},"steps":[%s],"always":[%s]}`,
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
		hourly, disk, deletes, sent, onBoot = 20, "0.097", `[{"kind":"server","name":"new","id":"i-1"}]`, nil, nil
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
	hourly = 40
	stops("dearer than the card", id, "boot", wire.FlowReasonOverBudget)
	id = start(first, remove)
	disk = "0"
	stops("no price", id, "boot", wire.FlowReasonPriceUnknown)
	id = start(first, fmt.Sprintf(boot, "again"), remove)
	onBoot = func() { hourly = 40 } // within the step's own limit
	stops("two steps over the total", id, "again", wire.FlowReasonOverBudget, "boot")

	mine := `{"kind":"server","name":"new","id":"i-1"},`
	for name, listed := range map[string]string{
		"an old machine":            `{"kind":"server","name":"old","id":"i-old"}`,
		"one old disk too":          mine + `{"kind":"disk","name":"sys","id":"d-1"},{"kind":"disk","name":"old","id":"d-old"}`,
		"no id":                     mine + `{"kind":"disk","name":"sys"}`,
		"an address of another one": mine + `{"kind":"ip","name":"public","id":"192.0.2.9","parentId":"i-old"}`,
		"a manual snapshot":         mine + `{"kind":"snapshot","name":"kept","id":"s-1","parentId":"d-1"}`,
	} {
		id = start(first, remove)
		deletes = "[" + listed + "]"
		stops(name, id, "drop", wire.FlowReasonTargetNotOwned, "boot")
	}
	id = start(first, fmt.Sprintf(drop, "drop", `"server"`))
	deletes = "[" + mine + `{"kind":"disk","name":"sys","id":"d-1"}]`
	stops("a kind the flow does not name", id, "drop", wire.FlowReasonTargetNotOwned, "boot")
	id = start(first, report, remove)
	deletes = `[{"kind":"server","name":"old","id":"i-old"}]`
	stops("a reading tool claiming a machine", id, "drop", wire.FlowReasonTargetNotOwned, "boot")

	// What a tool says went wrong is in the run's log, without its secrets.
	id = start(first, remove)
	bootError = "quota exceeded, key ghp_CANARY0123456789abcdefghijklmnopqrstuv"
	drive(id)
	var logged string
	mcpCheck.NoError(t, app.sqlDB().QueryRowContext(ctx, "SELECT text FROM app_flow_run_events WHERE run_id=? AND level='output'", id).Scan(&logged))
	mcpCheck.True(t, strings.Contains(logged, "quota exceeded") && !strings.Contains(logged, "CANARY"), logged)
	bootError = ""

	// A reused group the plugin also names elsewhere could still be deleted.
	id = start(first, remove)
	deletes, attached = `[{"kind":"server","name":"new","id":"i-1"},{"kind":"security_group","name":"reused","id":"sg-old"}]`, "sg-old"
	stops("a kept group named twice", id, "drop", wire.FlowReasonTargetNotOwned, "boot")
	attached = ""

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
	asked, _ = card(id, "drop") // the engine sends the first, and asks about the next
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

	id = start(first, remove)
	onBoot = func() { control(id, wire.FlowActionPause) }
	drive(id)
	upgrade()
	control(id, wire.FlowActionResume)
	asked, _ = card(id, "drop")
	mcpCheck.Equal(t, http.StatusOK, confirm(asked))
	deletes = "[" + mine + `{"kind":"disk","name":"sys","id":"d-1"}]`
	stops("one more deletion than the card showed", id, "drop", wire.FlowReasonTargetNotOwned, "boot")

	// A timed step whose tool no longer counts as spending is not sent at all.
	id = start(first, remove)
	tools = strings.Replace(tools, `"boot":{"risk":"cost"`, `"boot":{"risk":"write"`, 1)
	upgrade()
	stops("no longer a spending tool", id, "boot", wire.FlowReasonPluginChanged)
}
