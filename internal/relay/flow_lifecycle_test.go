package relay

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"io"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/wire"
)

const flowDefinitionTools = `{
	"offer":{"risk":"read","role":"quote_server","label":{"en":"Quote"}},
	"boot":{"risk":"cost","role":"create_server","previewTool":"plan","creates":["server"],"label":{"en":"Create"}},
	"drop":{"risk":"delete","role":"release_server","previewTool":"plan_drop","label":{"en":"Delete"}},
	"plan":{"risk":"read","internal":true,"label":{"en":"Plan"}},
	"plan_drop":{"risk":"read","internal":true,"label":{"en":"Plan delete"}},
	"change":{"risk":"write","label":{"en":"Change"}},
	"report":{"risk":"read","label":{"en":"Report"}}}`

const flowDefinitionConnect = `,"description":{"zh":"服务器","en":"Servers"},"connect":{"site":{"id":"mosaic","name":{"en":"Mosaic"}},"methods":[{"id":"token",
		"type":"secret","label":{"en":"Token"},"credentialType":"api_token","fields":[{"key":"token","label":{"en":"Token"},"secret":true,"vaultField":"token"}],
		"delivery":{"mode":"service","header":{"name":"Authorization","prefix":"Bearer ","field":"token"}}}]}`

const flowDefinitionSample = `{"schema":1,"product":{"id":"shop","name":"Shop"},"kind":"release",
	"inputs":[{"id":"version","label":{"zh":"版本","en":"Version"},"role":"version","pattern":"\\d+\\.\\d+\\.\\d+"}],
	"limits":{"cost":{"amountMinor":500,"currency":"CNY"},"minutes":240},
	"preflight":[{"id":"candidate","label":{"zh":"候选在","en":"Candidate"},"check":{"tool":{"plugin":"mosaic","name":"report"},"path":"ready","equals":true}}],
	"steps":[{"id":"boot","label":{"zh":"开机","en":"Boot"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"boot",
		"args":{"name":{"$join":["shop-",{"$input":"version"}]},"autoReleaseAt":{"$releaseAt":true}},"cap":{"amountMinor":500,"currency":"CNY"},"maxMinutes":180}},
		{"id":"point","label":{"zh":"改指向","en":"Point"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"change","args":{"to":{"$from":"boot.address"}}}}],
	"undo":[],
	"always":[{"id":"drop","label":{"zh":"删机器","en":"Delete"},"kind":"tool","timeoutSec":60,"tool":{"plugin":"mosaic","name":"drop",
		"args":{"id":{"$from":"boot.id"}},"deletes":{"kinds":["server"],"max":1}}}]}`

// flowTestReply is what a fixture's tool answers beyond its data: an error it
// reports, or a response that does not arrive whole.
type flowTestReply struct {
	data         any
	said, broken string
	isError      bool
}

// flowTestVendor stands for the service behind the fixture plugin: it answers
// every tool call, and leaves the rest of the protocol to the fixture.
func flowTestVendor(app *App, answer func(tool string, args gin.H, request []byte) any) {
	client := app.mcp.upstream.outbound.client
	prior := client.Transport
	client.Transport = opsTestTransport(func(req *http.Request) (*http.Response, error) {
		raw, err := io.ReadAll(req.Body)
		if err != nil {
			return nil, err
		}
		var in struct {
			Method string
			Params struct {
				Name      string
				Arguments gin.H
			}
		}
		if err := json.Unmarshal(raw, &in); err != nil || in.Method != "tools/call" {
			req.Body = io.NopCloser(bytes.NewReader(raw))
			return prior.RoundTrip(req)
		}
		said := answer(in.Params.Name, in.Params.Arguments, raw)
		reply, ok := said.(flowTestReply)
		if !ok {
			reply.data = said
		}
		content := []gin.H{}
		if reply.said != "" {
			content = append(content, gin.H{"type": "text", "text": reply.said})
		}
		body, err := json.Marshal(gin.H{"jsonrpc": "2.0", "id": 1,
			"result": gin.H{"content": content, "structuredContent": reply.data, "isError": reply.isError}})
		switch reply.broken {
		case "denied":
			return &http.Response{StatusCode: http.StatusForbidden, Body: http.NoBody}, nil
		case "deadline":
			return nil, context.DeadlineExceeded
		case "timeout":
			return nil, http.ErrHandlerTimeout
		case "disconnect":
			return nil, io.ErrUnexpectedEOF
		case "garbled":
			body = body[:len(body)/2]
		}
		return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(bytes.NewReader(body)),
			Header: http.Header{"Content-Type": {"application/json"}}}, err
	})
}

// flowTestQuote is a preview of a server billed by the hour.
func flowTestQuote(hourly int64, disk string, at time.Time) gin.H {
	return gin.H{"summary": wire.LocalText{ZH: "开一台", EN: "One server"},
		"quote": &wire.OpsQuote{Per: "hour", MaxPerHour: &wire.Money{AmountMinor: hourly, Currency: "CNY"}, VendorTime: at.UTC().Format(time.RFC3339),
			Traffic: &wire.OpsQuoteTraffic{UnitPerGB: wire.Money{AmountMinor: 50, Currency: "CNY"}, BandwidthMbps: 3}},
		"serverQuote": gin.H{"prices": gin.H{"currency": "CNY", "diskPerHour": json.Number(disk)}}}
}

func flowDefinitionsAndPreviews(t *testing.T) {
	app, router, daemon := setupMCP(t)
	ctx := t.Context()
	declared := flowDefinitionConnect
	t.Cleanup(func() { mcpCheck.NoError(t, app.flowStore().purgeOwner(context.Background(), "user-alice")) })
	guide := map[string][]byte{"skills/mosaic/SKILL.md": []byte("# Mosaic\n")}
	serveSignedAddonFixture(t, app, "official", "1.0.0", declared, addonFixtureOptions{category: "ops", protocol: "1.3", tools: flowDefinitionTools, assets: guide})
	web := relaytestHTTP(router, "alice")
	added := web.Request(http.MethodPost, "/v1/ops/connections", shownConnection(t, web, opsConnectionInput{CatalogID: "mosaic",
		Scope: "user", IdempotencyKey: "flows", Fields: map[string]string{"token": "flow-fixture"}}))
	mcpCheck.Equal(t, http.StatusOK, added.Code, added.Body.String())
	var connection struct{ ServiceID string }
	mcpCheck.NoError(t, json.Unmarshal(added.Body.Bytes(), &connection))
	service, err := app.mcp.store.getService(ctx, connection.ServiceID)
	mcpCheck.NoError(t, err)
	awaitAddonActive(t, app, service.AddonInstallID)

	// The vendor behind the plugin: what it quotes is set by each case, and
	// every tool it is asked for is recorded.
	disk, skew, traffic, hourly := "0.097", time.Duration(0), true, int64(20)
	var called []string
	flowTestVendor(app, func(tool string, _ gin.H, _ []byte) any {
		called = append(called, tool)
		data := gin.H{"ready": true}
		switch tool {
		case "plan":
			data = flowTestQuote(hourly, cmp.Or(disk, "0"), time.Now().Add(skew))
			if !traffic {
				data["quote"].(*wire.OpsQuote).Traffic = nil
			}
		}
		return data
	})

	definition := func(edit func(*wire.FlowDefinition)) wire.FlowDefinition {
		var def wire.FlowDefinition
		mcpCheck.NoError(t, json.Unmarshal([]byte(flowDefinitionSample), &def))
		if edit != nil {
			edit(&def)
		}
		return def
	}
	send := func(path string, body any, status int, into any) {
		t.Helper()
		method := http.MethodPost
		if body == nil {
			method = http.MethodGet
		}
		reply := web.Request(method, path, body)
		mcpCheck.Equal(t, status, reply.Code, path, reply.Body.String())
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), into))
	}

	body := "#!/bin/sh\n"
	script := func(mode string) wire.FlowStep {
		return wire.FlowStep{ID: "notes", Label: wire.LocalText{ZH: "脚本", EN: "Script"}, Kind: wire.FlowStepEntry, TimeoutSec: 60,
			Entry: &wire.FlowEntry{Machine: "m-mcp-fixture", Entry: "shop", Mode: mode,
				Args:   json.RawMessage(`{"version":{"$join":["v",{"$input":"version"}]}}`),
				Script: wire.FlowScript{Path: "release.sh", Commit: "0123456789012345678901234567890123456789", SHA256: sha256Hex([]byte(body))}}}
	}

	// Each bad sample is refused at the step and field that are wrong.
	args := func(step int, raw string) func(*wire.FlowDefinition) {
		return func(d *wire.FlowDefinition) { d.Steps[step].Tool.Args = json.RawMessage(raw) }
	}
	hold := func(kind string, addresses ...string) func(*wire.FlowDefinition) {
		return func(d *wire.FlowDefinition) {
			d.Kind = cmp.Or(kind, d.Kind)
			for i, address := range addresses {
				d.Steps = append(d.Steps, wire.FlowStep{ID: []string{"use", "again"}[i], Label: d.Steps[0].Label, Kind: wire.FlowStepHold,
					TimeoutSec: 60, Hold: &wire.FlowHold{MaxMinutes: 1, Address: json.RawMessage(address)}})
			}
		}
	}
	for _, bad := range []struct {
		name              string
		edit              func(*wire.FlowDefinition)
		step, field, code string
	}{
		{"a read step posing as the cleanup", func(d *wire.FlowDefinition) { d.Always[0].Tool.Name = "report" }, "boot", "tool.name", "cleanup_missing"},
		{"something built while undoing", func(d *wire.FlowDefinition) {
			d.Undo, d.Always = []wire.FlowStep{d.Steps[0]}, nil
			d.Undo[0].ID = "again"
		}, "again", "tool.name", "cleanup_missing"},
		{"minutes no price can hold", func(d *wire.FlowDefinition) { d.Steps[0].Tool.MaxMinutes = math.MaxInt }, "boot", "tool.maxMinutes", "invalid"},
		{"a rollback to nowhere", func(d *wire.FlowDefinition) { d.Steps = append(d.Steps, script(wire.JobModeRollback)) }, "notes", "entry.args", "invalid"},
		{"a confirmation while cleaning up", func(d *wire.FlowDefinition) {
			d.Always = append(d.Always, wire.FlowStep{ID: "sure", Label: d.Always[0].Label, Kind: wire.FlowStepConfirm, TimeoutSec: 60})
		}, "sure", "kind", "not_allowed"},
		{"nothing deletes what is created", func(d *wire.FlowDefinition) { d.Always = nil }, "boot", "tool.name", "cleanup_missing"},
		{"a plugin that is not installed", func(d *wire.FlowDefinition) { d.Steps[1].Tool.Plugin = "absent" }, "point", "tool.name", "not_installed"},
		{"a timed tool without a release time", args(0, `{}`), "boot", "tool.args", "release_time_required"},
		{"a later step's output", args(0, `{"a":{"$from":"point.x"},"b":{"$releaseAt":true}}`), "boot", "tool.args.a", "invalid"},
		{"a key in the arguments", args(1, `{"userData":"ghp_CANARY0123456789abcdefghijklmnopqrstuv"}`), "point", "tool.args.userData", "secret"},
		{"an environment over its limit", func(d *wire.FlowDefinition) { d.Kind, d.Limits.Cost.AmountMinor = "environment", 600 }, "", "limits.cost", "too_large"},
		{"an address outside an environment", hold("", `"https://staging.example.com"`), "use", "hold.address", "not_allowed"},
		{"a private environment address", hold("environment", `"https://10.0.0.8/"`), "use", "hold.address", "invalid"},
		{"an address on this machine", hold("environment", `"https://localhost./"`), "use", "hold.address", "invalid"},
		{"a number a browser reads as an address", hold("environment", `"https://127.1/"`), "use", "hold.address", "invalid"},
		{"two environment addresses", hold("environment", `"https://staging.example.com"`, `"https://staging.example.com"`), "again", "hold.address", "too_many"},
		{"a private check address", func(d *wire.FlowDefinition) { d.Preflight[0].Check = wire.FlowCheck{URL: "https://10.0.0.8/x"} },
			"candidate", "preflight.check.url", "not_allowed"},
	} {
		var refused wire.FlowErrorResponse
		send("/v1/flows", wire.SaveFlow{App: "release", Name: bad.name, Definition: definition(bad.edit)}, http.StatusUnprocessableEntity, &refused)
		mcpCheck.True(t, slices.Contains(refused.Problems, wire.FlowProblem{StepID: bad.step, Field: bad.field, Code: bad.code}), bad.name, refused.Problems)
	}

	// A version is only ever added, and two versions can be compared.
	var first, second wire.FlowVersion
	save := wire.SaveFlow{App: "release", Name: "Release", Definition: definition(nil)}
	send("/v1/flows", save, http.StatusOK, &first)
	save.FlowID, save.BaseVersion, save.Definition = first.FlowID, 1, definition(func(d *wire.FlowDefinition) { d.Steps[1].TimeoutSec = 90 })
	send("/v1/flows", save, http.StatusOK, &second)
	var conflict wire.FlowErrorResponse
	send("/v1/flows", save, http.StatusConflict, &conflict)
	mcpCheck.True(t, conflict.Code == wire.FlowErrVersionConflict && conflict.Version != nil && *conflict.Version == 2, conflict)
	var detail wire.FlowDetail
	send("/v1/flows/"+first.FlowID+"?version=1", nil, http.StatusOK, &detail)
	mcpCheck.Equal(t, first.Digest, detail.Current.Digest)
	mcpCheck.Equal(t, 60, detail.Current.Definition.Steps[1].TimeoutSec)
	send("/v1/flows/"+first.FlowID+"?against=1", nil, http.StatusOK, &detail)
	mcpCheck.Equal(t, []wire.FlowStepDiff{{StepID: "point", Label: wire.LocalText{ZH: "改指向", EN: "Point"}, Change: "changed",
		Lines: []string{"- timeoutSec: 60", "+ timeoutSec: 90"}}}, detail.Diff.Steps)
	var other wire.FlowVersion
	send("/v1/flows", wire.SaveFlow{App: "release", Name: "Another", Definition: definition(nil)}, http.StatusOK, &other)
	var page, rest wire.FlowPage
	send("/v1/flows?limit=1", nil, http.StatusOK, &page)
	send("/v1/flows?limit=1&after="+page.Next, nil, http.StatusOK, &rest)
	mcpCheck.True(t, len(page.Flows) == 1 && len(rest.Flows) == 1 && rest.Next == "" && page.Flows[0].FlowID != rest.Flows[0].FlowID, page, rest)

	preview := func() (plan wire.FlowPlan, codes []string) {
		t.Helper()
		send("/v1/flows/"+first.FlowID+"/preview", wire.RunInput{Inputs: map[string]string{"version": "1.2.3"}}, http.StatusOK, &plan)
		for _, blocker := range plan.Blockers {
			mcpCheck.True(t, blocker.Next != nil, "a blocker says what to do next", blocker)
			codes = append(codes, blocker.Code)
		}
		return plan, codes
	}
	// 190 minutes: ¥0.20 an hour, the disk, and 3 Mbps flat out at ¥0.50 a GB.
	plan, codes := preview()
	cny := func(amount int64) wire.Money { return wire.Money{AmountMinor: amount, Currency: "CNY"} }
	mcpCheck.Len(t, codes, 0)
	mcpCheck.Equal(t, []wire.Money{cny(398), cny(64), cny(31), cny(236)}, // the total allows a fifth over the worst case
		[]wire.Money{plan.Cap.Total, plan.Cap.Compute, plan.Cap.Disk, plan.Cap.Traffic})
	mcpCheck.Equal(t, 3, len(plan.Asks), "boot, point and drop each need a yes")
	again, _ := preview()
	mcpCheck.Equal(t, plan.PlanDigest, again.PlanDigest)
	mcpCheck.True(t, !slices.ContainsFunc(called, func(name string) bool { return name == "boot" || name == "drop" || name == "change" }),
		"a preview only reads", called)
	disk = ""
	_, codes = preview()
	mcpCheck.Equal(t, []string{wire.FlowReasonPriceUnknown}, codes)
	disk, traffic = "0.097", false
	_, codes = preview()
	mcpCheck.Equal(t, []string{wire.FlowReasonPriceUnknown}, codes)
	disk, traffic, skew = "9", true, 3*time.Minute
	_, codes = preview()
	mcpCheck.Equal(t, []string{"clock_skew", wire.FlowReasonOverBudget, wire.FlowReasonOverBudget}, codes)
	disk, skew, hourly = "0.097", 0, math.MaxInt64
	plan, codes = preview()
	mcpCheck.Equal(t, []string{wire.FlowReasonPriceUnknown}, codes)
	mcpCheck.Equal(t, cny(0), plan.Cap.Total)
	hourly = 20

	plan, _ = preview()
	// A run keeps what each step is held to, and the digest is of what it keeps.
	var requested wire.FlowRun
	send("/v1/flow-runs", wire.RequestRun{FlowID: first.FlowID, Inputs: map[string]string{"version": "1.2.3"}, PlanDigest: plan.PlanDigest,
		IdempotencyKey: "kept"}, http.StatusOK, &requested)
	run, _, err := app.flowStore().get(ctx, "user-alice", requested.RunID)
	mcpCheck.NoError(t, err)
	var stored flowFrozen
	mcpCheck.NoError(t, json.Unmarshal([]byte(run.Plan), &stored))
	digest, err := stored.digest()
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, plan.PlanDigest, digest)
	mcpCheck.True(t, len(stored.Steps) == 3 && stored.Steps[0].BindingEpoch != "" && stored.Steps[2].DeleteLimit.Max == 1, stored.Steps)
	send("/v1/flow-runs/"+requested.RunID+"/control", wire.FlowControl{Action: wire.FlowActionStop, ExpectedRev: requested.Rev}, http.StatusOK, &requested)

	// A script step is checked on its computer, which only probes.
	save.BaseVersion, save.Scripts = 2, map[string]string{"release.sh": body}
	save.Definition = definition(func(d *wire.FlowDefinition) { d.Steps = append(d.Steps, script(wire.JobModeDeploy)) })
	var third wire.FlowVersion
	send("/v1/flows", save, http.StatusOK, &third)
	_, codes = preview()
	mcpCheck.Equal(t, []string{"machine_unsupported"}, codes)
	daemon.releaseJobCap = true
	done := make(chan struct{})
	probed := make(chan wire.JobStart, 1)
	go func() {
		for {
			select {
			case <-done:
				return
			case sent := <-daemon.send:
				var start wire.JobStart
				if sent.json.Type == wire.TypeJobStart && sent.json.Decode(&start) == nil {
					probed <- start
					app.handleDaemonFrame("m-mcp-fixture", mustFrame(t, wire.TypeJobStatus,
						wire.JobStatus{JobID: start.JobID, State: wire.JobStateRejected, RejectCode: wire.JobRejectDigest}))
				}
			}
		}
	}()
	defer close(done)
	_, codes = preview()
	mcpCheck.Equal(t, []string{wire.FlowReasonScriptMismatch}, codes)
	start := <-probed
	mcpCheck.True(t, start.Mode == wire.JobModeProbe && start.Version == "v1.2.3" && start.RC == "", start)

	// The check's tool may change what it does after the flow was saved.
	serveSignedAddonFixture(t, app, "official", "1.1.0", declared, addonFixtureOptions{category: "ops", protocol: "1.3", assets: guide,
		tools: strings.Replace(flowDefinitionTools, `"report":{"risk":"read"`, `"report":{"risk":"delete","previewTool":"plan_drop"`, 1)})
	path := "/v1/plugins/" + service.AddonInstallID
	var checked wire.PluginView
	send(path+":check-update", gin.H{}, http.StatusOK, &checked)
	send(path+":upgrade", gin.H{"version": "1.1.0", "previewHash": checked.AvailablePreviewHash}, http.StatusOK, &checked)
	awaitAddonActive(t, app, service.AddonInstallID)
	plan, _ = preview()
	mcpCheck.True(t, slices.ContainsFunc(plan.Blockers, func(b wire.FlowBlocker) bool {
		return b.StepID == "candidate" && b.Code == wire.FlowReasonDependencyBlocked
	}), plan.Blockers)

	// A switched off ability and a plugin turned off both stop it before asking.
	daemon.releaseJobCap = false
	saved := web.Request(http.MethodPatch, "/v1/ops/connections/"+connection.ServiceID+"/policy",
		gin.H{"policy": gin.H{"read": "direct", "write": "ask", "cost": "off", "delete": "ask", "unrated": "ask"}, "idempotencyKey": "no-cost"})
	mcpCheck.Equal(t, http.StatusOK, saved.Code, saved.Body.String())
	_, codes = preview()
	mcpCheck.True(t, slices.Contains(codes, wire.FlowReasonPolicyDenied), codes)
	_, err = app.setAddonState(ctx, "user-alice", service.AddonInstallID, "disabled", nil)
	mcpCheck.NoError(t, err)
	_, codes = preview()
	mcpCheck.True(t, slices.Contains(codes, wire.FlowReasonDependencyBlocked), codes)
}
