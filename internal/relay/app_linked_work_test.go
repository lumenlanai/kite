package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// An application the member allowed sees the member's own linked sessions and
// actions and nothing else, cannot widen that itself, and two writers of the
// same key never overwrite each other.
func TestLinkedWorkScope(t *testing.T) {
	app, router, daemon := setupMCP(t)
	ctx := t.Context()
	// Actions, lanes and to-dos go through the real database.
	pg := &MySQLStore{db: app.storage.db, log: zap.NewNop(), ctx: context.Background()}
	app.tasks, app.dossier = NewMysqlAgentTaskStore(pg), NewMysqlActionDossierStore(pg)
	const machine = "m-mcp-fixture"

	var ids []string
	for _, name := range []string{"cockpit", "other"} {
		decl := `,"app":{"views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"zh":"主页","en":"Main"}}],"entry":"main",
			"uses":["kite:kite_get_app_data","kite:kite_set_app_data"],"permissions":["conversations","action_files"]}`
		origin := serveAddonFixture(t, app, "1.0.0", `,"description":{"en":"App","zh":"应用"}`, nil, addonFixtureOptions{name: name,
			prefix: name, protocol: "1.3", app: decl, views: map[string][]byte{"com.lumenlan.kite/ui/main.html": []byte("<!doctype html><p>app</p>")},
			assets: map[string][]byte{"skills/" + name + "/SKILL.md": []byte("# App")}})
		ids = append(ids, installAddonFixture(t, app, router, "alice", previewAddonFixture(t, router, origin, name)).InstallID)
	}
	alice := relaytestHTTP(router, "alice")
	call := func(name string, args any) wire.AppCallReply {
		t.Helper()
		reply := alice.Request(http.MethodPost, "/v1/apps/"+ids[0]+"/calls",
			gin.H{"view": "main", "name": name, "arguments": args, "idempotencyKey": ""})
		var out wire.AppCallReply
		mcpCheck.NoError(t, json.Unmarshal(reply.Body.Bytes(), &out))
		return out
	}
	// read decodes what a successful call returned.
	read := func(into any, name string, args any) {
		t.Helper()
		reply := call(name, args)
		mcpCheck.Equal(t, "done", reply.Status, reply.Code)
		var envelope struct{ Content []struct{ Text string } }
		mcpCheck.NoError(t, json.Unmarshal(reply.Result, &envelope))
		mcpCheck.NoError(t, json.Unmarshal([]byte(envelope.Content[0].Text), into))
	}
	agent := func(method string, args any) wire.ActionToolResponse {
		t.Helper()
		return mcpTestCall(t, app, daemon, "s-mcp-fixture", method, args)
	}
	webLink := func(change wire.AppLinksChange) int {
		return alice.Request(http.MethodPut, "/v1/apps/"+ids[0]+"/links", change).Code
	}
	agentLink := func(change wire.AppLinksChange) string {
		return agent(sessiontools.SetAppData, gin.H{"app": "cockpit", "links": change}).ErrorCode
	}
	const key = "links:one"
	seeLinks := func(key string) (int, string) {
		reply := alice.Request(http.MethodGet, "/v1/apps/"+ids[0]+"/links?key="+key, nil)
		return reply.Code, reply.Body.String()
	}
	sessions := func(list ...wire.AppLinkedSession) wire.AppLinks { return wire.AppLinks{Sessions: list} }

	// Sessions in every state.
	app.authn.Issue("m-off", MachineScope{})
	app.authn.BindOwner("m-off", "user-alice")
	start := func(id, on, owner string, events ...phaseEvent) {
		t.Helper()
		mcpCheck.NoError(t, app.sessions.Start(wire.SessionStarted{SessionID: id, MachineID: on, Agent: "claude", Vendor: "claude-code", StartedBy: owner, TUI: true}))
		for _, event := range events {
			_, _, err := app.sessions.transitionPhase(id, event, "", "g-"+id, nil)
			mcpCheck.NoError(t, err)
		}
	}
	start("s-run", machine, "user-alice", phaseTurnStarted)
	start("s-queued", machine, "user-alice", phaseTurnStarted)
	app.sessionQuestions.Store("s-queued", wire.TermQuestions{SessionID: "s-queued", BatchID: "b1", Count: 1, Mode: "queued"})
	start("s-wait", machine, "user-alice", phaseTurnStarted)
	app.sessions.SetBlocked("s-wait", true, "")
	start("s-stall", machine, "user-alice", phaseTurnStarted, phaseTurnFailed)
	start("s-cut", "m-off", "user-alice", phaseTurnStarted)
	start("s-finished", "m-off", "user-alice", phaseTurnStarted, phaseTurnSucceeded)
	start("s-ended", "m-off", "user-alice", phaseClose)
	start("s-loose", machine, "user-alice")
	start("s-elsewhere", machine, "user-alice")
	start("s-bob", machine, "user-bob")

	// A codenamed action with a member task, a planned one and a blocked one.
	head, err := app.createActionDraft(ctx, "user-alice", userActor, createDraftInput{Codename: "Linked", Brief: "work", Goal: "# goal\nship"})
	mcpCheck.NoError(t, err)
	app.sessions.NoteDispatch("s-member", sessionDispatch{BySession: "s-mcp-fixture", Goal: "build", TaskID: head.ID, TaskRole: taskRoleMember, TaskLane: "J"})
	start("s-member", machine, "user-alice", phaseTurnStarted)
	contract := &LaneContract{Covers: []LaneCover{{Kind: "criterion", MilestoneID: "ms-1", Code: "C1"}, {Kind: "criterion", MilestoneID: "ms-0", Code: "C0"}},
		Deliverables: []LaneDeliverable{{Type: "pr", Value: "https://github.com/acme/widgets/pull/7", At: time.Now()},
			{Type: "pr", Value: "https://github.com/acme/" + convRedactionFixture + "/pull/9/files?x=hidden-tail", At: time.Now()}}}
	for _, lane := range []ActionLane{
		{LaneKey: "J", Title: "Build", Status: laneStatusRunning, SessionID: "s-member", Contract: contract},
		{LaneKey: "K", Title: "Later", Status: laneStatusPlanned, Contract: &LaneContract{Covers: []LaneCover{{MilestoneID: "ms-1", Code: "C2"}}}},
		{LaneKey: "M", Title: "Gone", Status: laneStatusDropped, Contract: &LaneContract{Covers: []LaneCover{{MilestoneID: "ms-1", Code: "C7"}},
			Deliverables: []LaneDeliverable{{Type: "pr", Value: "https://github.com/acme/widgets/pull/6", At: time.Now()}}}},
		{LaneKey: "L", Title: "Stuck", Status: laneStatusBlocked, Contract: &LaneContract{Covers: []LaneCover{{MilestoneID: "ms-1", Code: "C9"}}}},
	} {
		lane.TaskID, lane.Owner, lane.UpdatedAt = head.ID, "user-alice", time.Now()
		_, err = app.dossier.UpsertLane(ctx, lane)
		mcpCheck.NoError(t, err)
	}
	// A to-do waiting for the user always points at a card.
	_, _, err = app.decisions.CreateDecision(ctx, AgentDecision{ID: "dec-todo", Owner: "user-alice", Question: "Sign?", Status: "pending", CreatedAt: time.Now()})
	mcpCheck.NoError(t, err)
	_, err = app.updateActionDossier(ctx, "user-alice", userActor, head.ID, 0, []dossierOp{
		{Op: dossierOpUpsertTodo, Todo: &dossierTodoIn{Body: "Sign the form", Who: "user", DecisionID: "dec-todo"}},
		{Op: dossierOpUpsertTodo, Todo: &dossierTodoIn{Body: "Host follows up", Who: "host"}},
	})
	mcpCheck.NoError(t, err)
	_, err = app.dossier.PutDoc(ctx, ActionDocPut{Owner: "user-alice", TaskID: head.ID, Path: "报告/J.md", Kind: "report", Content: []byte("body text"), WriterKind: "session", Now: time.Now()})
	mcpCheck.NoError(t, err)
	secret := "sk-proj-" + strings.Repeat("a1", 12)
	_, _, err = app.decisions.CreateDecision(ctx, AgentDecision{ID: "dec-linked", Owner: "user-alice", SessionID: "s-run", TaskID: "tk_elsewhere", Question: "Use " + secret + " here?", Status: "pending", CreatedAt: time.Now().Add(-time.Hour)})
	mcpCheck.NoError(t, err)

	// Before anything is allowed: no reading, and the web page cannot link.
	// Arguments are judged before the permission is.
	mcpCheck.Equal(t, "mcp_input_invalid", call("kite_get_linked_work", gin.H{"key": "products"}).Code)
	mcpCheck.Equal(t, wire.AppErrPermissionRequired, call("kite_get_linked_work", gin.H{"key": key}).Code)
	mcpCheck.Equal(t, wire.AppErrPermissionRequired, call(sessiontools.ReadConversation, gin.H{"sessionId": "s-run"}).Code)
	mcpCheck.Equal(t, http.StatusForbidden, webLink(wire.AppLinksChange{Key: key, Add: sessions(wire.AppLinkedSession{ID: "s-run"})}))
	unseen, _ := seeLinks(key)
	mcpCheck.Equal(t, http.StatusForbidden, unseen)
	for _, id := range ids {
		allowed := alice.Request(http.MethodPost, "/v1/plugins/"+id+":set-permissions", gin.H{"choices": gin.H{"conversations": "allow", "action_files": "allow"}})
		mcpCheck.Equal(t, http.StatusOK, allowed.Code, allowed.Body.String())
	}

	// Reading a key stores nothing and leaves no record.
	seen, empty := seeLinks(key)
	mcpCheck.Equal(t, http.StatusOK, seen, empty)
	mcpCheck.Equal(t, "{}", empty)
	invalid, _ := seeLinks("products")
	mcpCheck.Equal(t, http.StatusBadRequest, invalid)
	var savedRows int
	mcpCheck.NoError(t, app.addons.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM addon_app_state WHERE install_id=? AND view=?", ids[0], appLinksView).Scan(&savedRows))
	mcpCheck.Equal(t, 0, savedRows)
	mcpCheck.Len(t, app.audit.Query(AuditQuery{Kind: "app.data_set", Limit: 10}), 0)

	// Someone else's session or an unknown action refuses the whole change.
	for _, add := range []wire.AppLinks{
		sessions(wire.AppLinkedSession{ID: "s-run"}, wire.AppLinkedSession{ID: "s-bob"}),
		{Sessions: []wire.AppLinkedSession{{ID: "s-run"}}, Actions: []wire.AppLinkedAction{{ID: "tk_missing"}}},
	} {
		mcpCheck.Equal(t, http.StatusNotFound, webLink(wire.AppLinksChange{Key: key, Add: add}))
		mcpCheck.Equal(t, "not_found", agentLink(wire.AppLinksChange{Key: key, Add: add}))
	}
	mcpCheck.NotContains(t, string(agent(sessiontools.GetAppData, gin.H{"app": "cockpit"}).Data), "linkKeys")
	// An application cannot write the table either way.
	mine := wire.AppLinksChange{Key: key, Add: sessions(wire.AppLinkedSession{ID: "s-loose"})}
	mcpCheck.Equal(t, wire.AppErrDataReserved, call(sessiontools.SetAppData, gin.H{"links": mine}).Code)
	mcpCheck.Equal(t, wire.AppErrDataReserved, call(sessiontools.SetAppData, gin.H{"key": key, "value": 1, "expectedVersion": 0}).Code)
	mcpCheck.Equal(t, http.StatusBadRequest, webLink(wire.AppLinksChange{Key: "products", Add: mine.Add}))

	// The web page and an agent change the same key at once: both survive.
	done := make(chan int)
	go func() {
		done <- webLink(wire.AppLinksChange{Key: key, Add: sessions(
			wire.AppLinkedSession{ID: "s-run", Roles: []string{"dev"}, Covers: []string{"C1", "C3"}},
			wire.AppLinkedSession{ID: "s-queued"}, wire.AppLinkedSession{ID: "s-wait"}, wire.AppLinkedSession{ID: "s-stall"})})
	}()
	mcpCheck.Equal(t, "", agentLink(wire.AppLinksChange{Key: key, Add: wire.AppLinks{
		Sessions: []wire.AppLinkedSession{{ID: "s-cut"}, {ID: "s-finished"}, {ID: "s-ended"}},
		Actions:  []wire.AppLinkedAction{{ID: head.ID, Lanes: map[string][]string{"L": {"C4"}}}},
		Pulls:    []wire.AppLinkedPull{{Repo: "acme/widgets", Number: 8, Covers: []string{"C3"}}},
	}}))
	mcpCheck.Equal(t, http.StatusOK, <-done)
	mcpCheck.Equal(t, "", agentLink(wire.AppLinksChange{Key: key, Remove: sessions(wire.AppLinkedSession{ID: "s-run", Covers: []string{"C3"}})}))
	var table wire.AppData
	mcpCheck.NoError(t, json.Unmarshal(agent(sessiontools.GetAppData, gin.H{"app": "cockpit", "key": key}).Data, &table))
	mcpCheck.Equal(t, []string{key}, table.LinkKeys)
	mcpCheck.Len(t, table.Links.Sessions, 7)
	var onPage wire.AppLinks
	_, body := seeLinks(key)
	mcpCheck.NoError(t, json.Unmarshal([]byte(body), &onPage))
	mcpCheck.Equal(t, *table.Links, onPage)
	for _, link := range table.Links.Sessions {
		if link.ID == "s-run" {
			mcpCheck.Equal(t, wire.AppLinkedSession{ID: "s-run", Roles: []string{"dev"}, Covers: []string{"C1"}}, link)
		}
	}

	// Each state lands in its own count, whatever the page shows.
	var work wire.LinkedWork
	read(&work, "kite_get_linked_work", gin.H{"key": key, "view": "sessions", "milestoneId": "ms-1", "limit": 2})
	// running: s-run, s-queued, s-member; the finished and ended ones are inactive.
	mcpCheck.Equal(t, wire.LinkedCounts{Running: 3, Waiting: 1, Stalled: 1, Offline: 1, Inactive: 2, BlockedLanes: 1}, work.Counts)
	mcpCheck.Equal(t, map[string]int{"": 6}, work.UnmatchedByRole)
	mcpCheck.Equal(t, "2", work.NextAfter)
	mcpCheck.Equal(t, "s-wait", work.Sessions[0].SessionID)
	mcpCheck.Equal(t, "native_prompt", work.Sessions[0].WaitingReason)
	mcpCheck.Equal(t, "running", work.Sessions[1].State)
	kinds := map[string]string{}
	for _, item := range work.Attention {
		kinds[item.Kind] = item.Title
		mcpCheck.True(t, item.Kind != "decision" || item.ActionID == "", "an unlinked action is not named")
	}
	mcpCheck.Equal(t, 3, work.AttentionTotal)
	mcpCheck.Equal(t, "Sign the form", kinds["todo"])
	mcpCheck.Contains(t, kinds["decision"], "here?")
	mcpCheck.NotContains(t, kinds["decision"], secret)

	// What the table says about a lane wins over the lane's own contract, and
	// only this milestone's entries of a contract count.
	read(&work, "kite_get_linked_work", gin.H{"key": key, "view": "covers", "milestoneId": "ms-1"})
	rows := map[string]wire.LinkedCover{}
	for _, row := range work.Covers {
		rows[row.Cover] = row
	}
	mcpCheck.Equal(t, map[string]wire.LinkedCover{
		"C1": {Cover: "C1", Running: 2, LanesOther: 1, Pulls: 2},
		"C2": {Cover: "C2", LanesPlanned: 1},
		"C3": {Cover: "C3", Pulls: 1},
		"C4": {Cover: "C4", LanesOther: 1},
	}, rows)
	mcpCheck.Len(t, work.Pulls, 3)
	var detail wire.LinkedWork
	read(&detail, "kite_get_linked_work", gin.H{"key": key, "view": "cover", "cover": "C1", "milestoneId": "ms-1"})
	mcpCheck.Len(t, detail.Sessions, 2)
	mcpCheck.Equal(t, []wire.LinkedLane{{ActionID: head.ID, Title: "Build", Status: laneStatusRunning, SessionID: "s-member"}}, detail.Lanes)
	mcpCheck.Len(t, detail.Pulls, 2)
	mcpCheck.Equal(t, wire.LinkedPull{Repo: "acme/widgets", Number: 7, URL: "https://github.com/acme/widgets/pull/7", Covers: []string{"C1"}}, detail.Pulls[0])
	delivered, err := json.Marshal(detail.Pulls[1])
	mcpCheck.NoError(t, err)
	mcpCheck.NotContains(t, string(delivered), convRedactionFixture)
	mcpCheck.NotContains(t, string(delivered), "hidden-tail")

	// A linked session's recent content: stored and not yet stored, masked,
	// without thinking, commands or files.
	app.convStore = newMemConvStore()
	_, err = app.handleConvStreamOpen(ctx, machine, "user-alice", 0, wire.ConvStreamOpen{SessionID: "s-run"})
	mcpCheck.NoError(t, err)
	stored := []wire.ConvItem{
		{ID: "u1", Seq: 1, Ver: 1, Kind: wire.ConvKindUser, Text: "stored " + secret},
		{ID: "t2", Seq: 2, Ver: 1, Kind: wire.ConvKindThinking, Text: "private musing"},
		{ID: "a3", Seq: 3, Ver: 1, Kind: wire.ConvKindAction, Tool: "Bash", State: "done",
			Summary: &wire.ConvActionSummary{Command: "cat hidden-command", Path: "/home/hidden-path", Desc: "look"}},
		{ID: "a4", Seq: 4, Ver: 1, Kind: wire.ConvKindAction, Tool: "Custom", State: "done", Summary: &wire.ConvActionSummary{Desc: "hidden-query"}},
	}
	items := make([]wire.ConvIngestItem, len(stored))
	for i, item := range stored {
		items[i] = wire.ConvIngestItem{Item: item, Src: wire.ConvSrc{Pos: item.Seq}, NavW: 92}
	}
	_, err = app.convStore.apply(ctx, machine, wire.ConvIngest{SessionID: "s-run", Batch: 1, Through: 4, Items: items})
	mcpCheck.NoError(t, err)
	answered := make(chan struct{})
	go func() {
		defer close(answered)
		timeout := time.After(5 * time.Second)
		for {
			select {
			case m := <-daemon.send:
				var req wire.ConvSnapshotRequest
				if m.json.Type != wire.TypeConvSnapshotRequest || m.json.Decode(&req) != nil {
					continue
				}
				frame, _ := wire.NewFrame(wire.TypeConvSnapshot, wire.ConvSnapshot{SessionID: req.SessionID, RequestID: req.RequestID, Epoch: "e",
					Support: wire.ConvSupport{Supported: true}, LastSeq: 5,
					Items: []wire.ConvItem{{ID: "x5", Seq: 5, Ver: 1, Kind: wire.ConvKindText, Text: "fresh " + secret + strings.Repeat(" z", 1500)}}})
				app.handleDaemonFrame(machine, frame, app.hub.DaemonGen(machine))
				return
			case <-timeout:
				return
			}
		}
	}()
	reply := call(sessiontools.ReadConversation, gin.H{"sessionId": "s-run"})
	<-answered
	mcpCheck.Equal(t, "done", reply.Status, reply.Code)
	for _, want := range []string{"stored ", "fresh ", "look"} {
		mcpCheck.Contains(t, string(reply.Result), want)
	}
	for _, hidden := range []string{secret, "private musing", "hidden-command", "hidden-path", "hidden-query"} {
		mcpCheck.NotContains(t, string(reply.Result), hidden)
	}
	// content[0].text and structuredContent carry the same truncated payload.
	mcpCheck.True(t, len(reply.Result) < 7000, "text is cut")

	// Its action's files are names and sizes only.
	var folder wire.AppFileLayer
	read(&folder, sessiontools.ListActionFiles, gin.H{"actionId": head.ID, "dir": "报告"})
	mcpCheck.Len(t, folder.Files, 1)
	mcpCheck.Equal(t, "报告/J.md", folder.Files[0].Path)
	mcpCheck.NotContains(t, string(call(sessiontools.ListActionFiles, gin.H{"actionId": head.ID, "dir": "报告"}).Result), "download")

	// Arguments off the list are refused before anything is looked up.
	for name, args := range map[string]gin.H{
		sessiontools.ReadConversation: {"sessionId": "s-bob", "afterSeq": 1},
		sessiontools.ListActionFiles:  {"actionId": head.ID, "codename": "Linked"},
	} {
		mcpCheck.Equal(t, "mcp_input_invalid", call(name, args).Code, name)
	}
	mcpCheck.Equal(t, "mcp_input_invalid", call(sessiontools.ReadConversation, gin.H{"sessionId": "s-run", "limit": 31}).Code)
	// Unlinked, someone else's, linked to another application, missing: one answer.
	other := alice.Request(http.MethodPut, "/v1/apps/"+ids[1]+"/links", wire.AppLinksChange{Key: key, Add: sessions(wire.AppLinkedSession{ID: "s-elsewhere"})})
	mcpCheck.Equal(t, http.StatusOK, other.Code, other.Body.String())
	refusal := call(sessiontools.ReadConversation, gin.H{"sessionId": "s-loose"})
	mcpCheck.Equal(t, "not_found", refusal.Code)
	for _, id := range []string{"s-bob", "s-elsewhere", "s-missing"} {
		mcpCheck.Equal(t, refusal, call(sessiontools.ReadConversation, gin.H{"sessionId": id}), id)
	}
	plain, err := app.createActionDraft(ctx, "user-alice", userActor, createDraftInput{Codename: "Unlinked", Brief: "other", Goal: "# goal\nother"})
	mcpCheck.NoError(t, err)
	for _, id := range []string{plain.ID, "tk_missing"} {
		mcpCheck.Equal(t, refusal, call(sessiontools.ListActionFiles, gin.H{"actionId": id}), id)
	}
	// Another member of the same install has a table of their own.
	theirs, err := app.linkedWork(ctx, "user-bob", ids[0], linkedQuery{Key: key})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, wire.LinkedCounts{}, theirs.Counts)

	// A session linked by itself stays readable once archived, and is not work to
	// match; someone else's still cannot be linked.
	old := wire.AppLinksChange{Key: "links:old", Add: sessions(wire.AppLinkedSession{ID: "s-solo"})}
	// Older sessions carry no action of their own; newer ones are given one.
	policy := app.sessions.lightActions
	app.sessions.lightActions = nil
	start("s-solo", machine, "user-alice")
	start("s-past", machine, "user-bob")
	app.sessions.lightActions = policy
	_, err = app.handleConvStreamOpen(ctx, machine, "user-alice", 0, wire.ConvStreamOpen{SessionID: "s-solo"})
	mcpCheck.NoError(t, err)
	_, err = app.convStore.apply(ctx, machine, wire.ConvIngest{SessionID: "s-solo", Batch: 1, Through: 1, Items: items[:1]})
	mcpCheck.NoError(t, err)
	mcpCheck.Equal(t, "", agentLink(old))
	for _, id := range []string{"s-solo", "s-past"} {
		app.sessions.Done(id, "closed")
		archived, err := app.sessions.ArchiveEndedDurable(id)
		mcpCheck.NoError(t, err)
		mcpCheck.True(t, archived, id)
	}
	mcpCheck.Equal(t, "not_found", agentLink(wire.AppLinksChange{Key: "links:old", Add: sessions(wire.AppLinkedSession{ID: "s-past"})}))
	var past wire.LinkedWork
	read(&past, "kite_get_linked_work", gin.H{"key": old.Key, "view": "sessions"})
	mcpCheck.Equal(t, "ended", past.Sessions[0].State)
	mcpCheck.Equal(t, map[string]int{}, past.UnmatchedByRole)
	mcpCheck.Equal(t, "done", call(sessiontools.ReadConversation, gin.H{"sessionId": "s-solo"}).Status)
	// Once its record is deleted nothing of it is described.
	mcpCheck.NoError(t, app.archiveRepo.Save(ctx, SessionArchive{ID: "ar-solo", SessionID: "s-solo", AccountID: "user-alice", Status: archiveStatusDeleted}))
	past = wire.LinkedWork{}
	read(&past, "kite_get_linked_work", gin.H{"key": old.Key, "view": "sessions"})
	mcpCheck.Equal(t, []wire.LinkedSession{{SessionID: "s-solo", State: "unavailable"}}, past.Sessions)
	mcpCheck.Equal(t, "not_found", call(sessiontools.ReadConversation, gin.H{"sessionId": "s-solo"}).Code)
	mcpCheck.Equal(t, "", agentLink(wire.AppLinksChange{Key: old.Key, Remove: old.Add}))

	// A full key refuses and keeps what it had; settings are not affected.
	before := string(agent(sessiontools.GetAppData, gin.H{"app": "cockpit", "key": key}).Data)
	big := wire.AppLinks{}
	for i := range appLinkedPulls {
		big.Pulls = append(big.Pulls, wire.AppLinkedPull{Repo: "acme/" + strings.Repeat("r", 200), Number: i + 100})
	}
	mcpCheck.Equal(t, wire.AppErrDataTooLarge, agentLink(wire.AppLinksChange{Key: key, Add: big}))
	mcpCheck.Equal(t, before, string(agent(sessiontools.GetAppData, gin.H{"app": "cockpit", "key": key}).Data))
	for i := 1; i < appLinksKeys; i++ {
		mcpCheck.Equal(t, "", agentLink(wire.AppLinksChange{Key: "links:v" + strconv.Itoa(i), Add: mine.Add}))
	}
	mcpCheck.Equal(t, wire.AppErrDataTooLarge, agentLink(wire.AppLinksChange{Key: "links:over", Add: mine.Add}))
	mcpCheck.Equal(t, "", agent(sessiontools.SetAppData, gin.H{"app": "cockpit", "key": "products", "value": 1, "expectedVersion": 0}).ErrorCode)
	// Removing the last entry removes the key.
	mcpCheck.Equal(t, "", agentLink(wire.AppLinksChange{Key: "links:v1", Remove: mine.Add}))
	mcpCheck.NotContains(t, string(agent(sessiontools.GetAppData, gin.H{"app": "cockpit"}).Data), `"links:v1"`)

	// As many member tasks as one read returns may not be all of them.
	for i := range laneListLimit {
		_, err = app.dossier.UpsertLane(ctx, ActionLane{TaskID: head.ID, Owner: "user-alice", LaneKey: "N" + strconv.Itoa(i), Status: laneStatusPlanned, UpdatedAt: time.Now()})
		mcpCheck.NoError(t, err)
	}
	mcpCheck.Contains(t, string(agent("kite_get_linked_work", gin.H{"app": "cockpit", "key": key}).Data), `"unavailableSources":["lanes"]`)

	// A member who has used their share leaves the others theirs; a used up
	// install stops everyone.
	now := time.Now()
	for app.appCallRate.allowAppCall("user-alice", ids[0], now) {
	}
	mcpCheck.Equal(t, wire.AppErrRateLimited, call("kite_get_linked_work", gin.H{"key": key}).Code)
	mcpCheck.True(t, app.appCallRate.allowAppCall("user-bob", ids[0], now))
	for i := 0; i < appCallsPerInstall && app.appCallRate.allowAppCall("user-"+strconv.Itoa(i), ids[0], now); i++ {
	}
	mcpCheck.True(t, !app.appCallRate.allowAppCall("user-carol", ids[0], now))
}
