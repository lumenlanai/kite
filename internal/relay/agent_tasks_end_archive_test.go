package relay

import (
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/relay/dbpolicy/dbpolicytest"
	"github.com/lumenlanai/kite/wire"
)

func TestConvV1RecordConvertsToStream(t *testing.T) {
	pg, closeDB := openTestMySQL(t, requireMySQLDSN(t))
	t.Cleanup(closeDB)
	ctx := dbpolicytest.FixtureContext(t.Context())
	a := NewAppWithDeps(&Config{SessionArchiveEnable: true}, zap.NewNop(), AppDeps{DB: pg, Archive: NewMysqlArchiveRepo(pg)})
	a.archiveStore = &localArchiveStore{base: t.TempDir()}
	const owner = "u-v1-convert"
	const text = "first message from the v1 fixture"
	now := time.Now().UTC()
	seed := func(id, sid, state string, sessionRow bool, seqs ...int64) {
		t.Helper()
		if sessionRow {
			if _, err := pg.db.ExecContext(ctx, `INSERT INTO sessions (id,machine_id,workspace,running,phase,started_at,ended_at,updated_at)
				VALUES (?,'m-v1','/tmp/v1',0,'ended',?,?,?)`, sid, now.Add(-time.Minute), now, now); err != nil {
				t.Fatal(err)
			}
		}
		row := SessionArchive{ID: id, SessionID: sid, AccountID: owner, MachineID: "m-v1", Vendor: "codex", Workspace: "/tmp/v1",
			Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: now}
		if err := a.archiveRepo.Save(ctx, row); err != nil {
			t.Fatal(err)
		}
		items := []wire.ConvItem{{Kind: wire.ConvKindUser, Text: text}, {ID: "response", Seq: 2, Kind: wire.ConvKindText, Text: "received"},
			{ID: "last", Seq: 3, Ver: 1, Kind: wire.ConvKindText, Text: "last"}}
		if len(seqs) == 3 {
			items = []wire.ConvItem{{ID: "a", Seq: seqs[0], Kind: wire.ConvKindUser, Text: text},
				{ID: "b", Seq: seqs[1], Kind: wire.ConvKindText, Text: "received"}, {ID: "c", Seq: seqs[2], Kind: wire.ConvKindText, Text: "last"}}
		}
		rec := wire.ConvRecord{Schema: wire.ConvRecordSchema, Version: 1, SessionID: sid, MachineID: row.MachineID, Vendor: row.Vendor,
			StartedAt: now.Add(-time.Minute).UnixMilli(), EndedAt: now.UnixMilli(), Complete: true, Outcome: wire.ConvRecordOutcome{Code: "ok"},
			Source: wire.ConvRecordSourceNative, Items: items, LastSeq: 3, Counts: wire.ConvRecordCounts{Messages: 3}}
		digest, err := a.putSessionRecord(ctx, row, rec)
		if err != nil {
			t.Fatal(err)
		}
		if err := a.archiveRepo.(archiveRecordStore).SetArchiveRecord(ctx, row, ArchiveRecordState{
			State: state, Source: rec.Source, Version: 1, Items: 3, Digest: digest, At: now,
		}); err != nil {
			t.Fatal(err)
		}
	}
	run := func() {
		t.Helper()
		if _, err := a.convertConvV1(ctx); err != nil {
			t.Fatal(err)
		}
	}
	progress := func(remaining, failed int64) {
		t.Helper()
		out, err := a.historyToolList(ctx, owner, sessionToolArgs{})
		if err != nil {
			t.Fatal(err)
		}
		got := out.(wire.HistorySessionPage).LegacyRecords
		if got == nil || got.Remaining != remaining || got.Failed != failed {
			t.Fatalf("conversion progress %+v, want remaining=%d failed=%d", got, remaining, failed)
		}
	}
	assertRecord := func(sid string, version int) {
		t.Helper()
		snap, code := a.recordSnapshotForTool(ctx, owner, wire.ConvSnapshotRequest{SessionID: sid})
		if code != "" || snap.Record == nil || snap.Record.Version != version || snap.Record.Outcome.Code != "ok" || len(snap.Items) != 3 || snap.Items[0].Text != text {
			t.Fatalf("record v%d: %+v, code=%q", version, snap, code)
		}
	}
	count := func(table, sid string) int {
		t.Helper()
		query := `SELECT COUNT(*) FROM ` + table
		var args []any
		if sid != "" {
			query += ` WHERE session_id=?`
			args = append(args, sid)
		}
		var n int
		if err := pg.db.QueryRowContext(ctx, query, args...).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	seed("arch-first", "s-v1-first", "ready", true)
	seed("arch-superseded", "s-v1-superseded", "superseded", false)
	seed("arch-gaps", "s-v1-gaps", "ready", true, 1, 2, 5)
	seed("arch-repeated-seq", "s-v1-repeated-seq", "ready", true, 2, 2, 3)
	progress(3, 0)
	run()
	progress(0, 0)
	assertRecord("s-v1-first", 2)
	for sid, want := range map[string][]int64{"s-v1-gaps": {1, 2, 5}, "s-v1-repeated-seq": {1, 2, 3}} {
		assertRecord(sid, 2)
		snap, _ := a.recordSnapshotForTool(ctx, owner, wire.ConvSnapshotRequest{SessionID: sid})
		var seqs []int64
		for _, item := range snap.Items {
			seqs = append(seqs, item.Seq)
		}
		if !slices.Equal(seqs, want) || snap.LastSeq != want[2] || snap.Items[2].Text != "last" {
			t.Fatalf("%s converted seqs %v lastSeq %d, want %v", sid, seqs, snap.LastSeq, want)
		}
	}
	seed("arch-no-session", "s-v1-no-session", "ready", false)
	seed("arch-interrupted", "s-v1-interrupted", "ready", false)
	longID := strings.Repeat("x", 188)
	seed(longID, "s-v1-long-id", "ready", false)
	a.convV1.beforeSwitch = func() error { return errors.New("test interruption") }
	run()
	progress(3, 3)
	var failure string
	if err := pg.db.QueryRowContext(ctx, `SELECT record_failure FROM session_archives WHERE id=?`, longID).Scan(&failure); err != nil || failure != "v1c_refused" {
		t.Fatalf("long archive ID failure=%q error=%v", failure, err)
	}
	staged := "v1c:arch-interrupted"
	for _, table := range []string{"conv_streams", "conv_items", "conv_paths"} {
		if n := count(table, "s-v1-interrupted"); n != 0 {
			t.Fatalf("v0.49 could see %d staged rows in %s", n, table)
		}
	}
	if _, err := a.convStore.stream(ctx, "s-v1-interrupted"); !errors.Is(err, sql.ErrNoRows) {
		t.Fatalf("real stream before switch: %v", err)
	}
	if s, err := a.convStore.stream(ctx, staged); err != nil || s.State != "converting" {
		t.Fatalf("staging stream: %+v, %v", s, err)
	}
	assertRecord("s-v1-interrupted", 1)
	before := count("session_archives", "")
	if _, err := a.convArchive(ctx); err != nil || count("session_archives", "") != before {
		t.Fatalf("original archive job published a staged stream: %v", err)
	}
	if _, err := pg.db.ExecContext(ctx, `UPDATE session_archives SET record_at=NOW(6)-INTERVAL 1 HOUR WHERE id IN ('arch-interrupted','arch-no-session')`); err != nil {
		t.Fatal(err)
	}
	a.convV1.beforeSwitch = nil
	run()
	progress(1, 1)
	assertRecord("s-v1-interrupted", 2)
	assertRecord("s-v1-no-session", 2)
	for _, table := range []string{"conv_streams", "conv_items", "conv_paths"} {
		if n := count(table, staged); n != 0 {
			t.Fatalf("retry left %d staged rows in %s", n, table)
		}
	}
	seed("arch-tomb", "s-v1-tomb", "ready", true)
	tomb := v1cStagingID("arch-tomb")
	if _, err := pg.db.ExecContext(ctx, "INSERT INTO conv_streams(session_id,owner,machine_id,vendor,state,updated_at) VALUES (?,?,'m-v1','codex','deleted',NOW(6))", tomb, owner); err != nil {
		t.Fatal(err)
	}
	run()
	assertRecord("s-v1-tomb", 2)
	mcpCheck.Equal(t, 0, count("conv_streams", tomb), "conversion left the staging tombstone")
}

func TestEndActionArchivesSessionsAndKeepsThemReadable(t *testing.T) {
	ctx := t.Context()
	a := newTestApp()
	a.archiveStore = &localArchiveStore{base: t.TempDir()}
	const owner, guest, machine, action = "u-a", "u-guest", "m-archive", "tk_archive_action"
	const host, member, former, removed, restarted = "s-h", "s-m", "s-f", "s-n", "s-k"
	const hostText = "主持的最后一轮保留在这里"
	daemon := seedSharedMachine(a, owner, guest, machine, MachineScope{}, MachineScope{})
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	if err := a.tasks.CreateTask(ctx, AgentTask{
		ID: action, Owner: owner, MainSessionID: host, Title: "归档回看",
		Codename: "归档回看", CodenameKey: "归档回看", State: actionStateActive, CreatedAt: now, UpdatedAt: now,
	}); err != nil {
		t.Fatal(err)
	}
	retro := "## 目标对照\n行动结束后可回看\n## 花费\n无外部费用\n## 失效模式\n对话归档未到达\n" +
		"## 做得好与不好\n保留可读取的记录\n## 派活策略评估\n在同一台机器验证\n## 改进项\n- 保留回看说明，Skill@1\n"
	if _, err := a.dossier.PutDoc(ctx, ActionDocPut{Owner: owner, TaskID: action, Path: actionRetroPath,
		Kind: "report", Content: []byte(retro), WriterKind: "session", WriterID: host, Now: now}); err != nil {
		t.Fatal(err)
	}
	archiveIDs := map[string]string{host: "arch_h", member: "arch_m", former: "arch_f", removed: "arch_n", restarted: "arch_k"}
	records := a.archiveRepo.(archiveRecordStore)
	for _, fixture := range []struct{ id, role, text string }{
		{host, taskRoleMain, hostText}, {member, taskRoleMember, "成员完成"},
		{former, taskRoleFormer, "前任主持已交接"}, {removed, taskRoleMember, "成员已收起"},
		{restarted, taskRoleMember, "成员结束后重挂"},
	} {
		a.sessions.NoteDispatch(fixture.id, sessionDispatch{TaskID: action, TaskRole: fixture.role})
		if err := a.sessions.Start(wire.SessionStarted{SessionID: fixture.id, MachineID: machine,
			Agent: "claude", Vendor: "claude-code", Workspace: "/home/a", StartedBy: owner}); err != nil {
			t.Fatal(err)
		}
		if fixture.id != host {
			if _, _, err := a.sessions.DoneDurable(fixture.id, "ok", false); err != nil {
				t.Fatal(err)
			}
		}
		row := SessionArchive{ID: archiveIDs[fixture.id], SessionID: fixture.id, AccountID: owner,
			MachineID: machine, Vendor: "claude-code", Workspace: "/home/a", Status: archiveStatusArchived,
			StorageStatus: archiveStored, ArchivedAt: now}
		if err := a.archiveRepo.Save(ctx, row); err != nil {
			t.Fatal(err)
		}
		items := []wire.ConvItem{
			{ID: "question", Seq: 1, Kind: wire.ConvKindUser, Text: "请保留这段对话"},
			{ID: "answer", Seq: 2, Kind: wire.ConvKindText, Text: fixture.text},
			{ID: "followup", Seq: 3, Kind: wire.ConvKindUser, Text: "我会回来看"},
		}
		record := wire.ConvRecord{Schema: wire.ConvRecordSchema, Version: wire.ConvRecordVersion, SessionID: fixture.id,
			TaskID: action, MachineID: machine, Vendor: row.Vendor, Workspace: row.Workspace,
			StartedAt: now.Add(-time.Minute).UnixMilli(), EndedAt: now.UnixMilli(), Outcome: wire.ConvRecordOutcome{Code: "ok"},
			Source: wire.ConvRecordSourceNative, Complete: true, Items: items, LastSeq: 3,
			Counts: wire.ConvRecordCounts{Messages: 3, TextBytes: len(items[0].Text) + len(items[1].Text) + len(items[2].Text)}}
		digest, err := a.putSessionRecord(ctx, row, record)
		if err != nil {
			t.Fatal(err)
		}
		if err := records.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady,
			Source: wire.ConvRecordSourceNative, Version: wire.ConvRecordVersion, Items: 3, Digest: digest, At: now}); err != nil {
			t.Fatal(err)
		}
	}
	if s, ok := a.sessions.Get(host); !ok || !s.Running || s.EndedAt != nil || !a.sessionAccessibleTo(guest, host) {
		t.Fatalf("fixture must have a running host and a machine guest: %+v", s)
	}
	oldWaits := currentTaskTidyWaits()
	taskEndCloseDelay, taskEndSelfTurnWait, taskEndStopWait, taskEndArchiveWait = time.Millisecond, 20*time.Millisecond, time.Second, time.Second
	t.Cleanup(func() {
		taskEndCloseDelay, taskEndSelfTurnWait, taskEndStopWait, taskEndArchiveWait = oldWaits.closeDelay, oldWaits.selfTurn, oldWaits.stop, oldWaits.archive
	})
	read := func(actor, name, field, value string) (any, error) {
		args, err := json.Marshal(map[string]string{field: value})
		if err != nil {
			t.Fatal(err)
		}
		return a.sessionToolRead(ctx, actor, name, args)
	}
	list := func(actor string) []string {
		t.Helper()
		out, err := read(actor, sessiontools.List, "actionId", action)
		if err != nil {
			t.Fatal(err)
		}
		views := out.(map[string]any)["sessions"].([]sessionToolView)
		var ids []string
		for _, v := range views {
			ids = append(ids, v.ID)
		}
		return ids
	}
	archived := func(id string) Session {
		t.Helper()
		s, found, err := a.sessions.GetArchived(ctx, id)
		if err != nil || !found || s.ArchivedAt == nil {
			t.Fatalf("%s archived row = %+v, found=%t, error=%v", id, s, found, err)
		}
		return s
	}
	waitTidy := func(ids ...string) {
		t.Helper()
		deadline := time.Now().Add(4 * time.Second)
		for _, id := range ids {
			for a.tidy.isActive(id) && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			if a.tidy.isActive(id) {
				t.Fatalf("tidy did not finish for %s", id)
			}
		}
	}
	a.retirePreviousMain(owner, action, former, false)
	waitTidy(former)
	archived(former)
	credential := agentCredential{ID: "archive-fixture", Owner: owner, Scopes: agentScopes, Machines: []string{machine}, ExpiresAt: time.Now().Add(time.Hour)}
	if err := a.agentAuth.createCredential(ctx, credential); err != nil {
		t.Fatal(err)
	}
	guestCredential := agentCredential{ID: "guest-fixture", Owner: guest, Scopes: agentScopes, Machines: []string{machine}}
	otherMachine := credential
	otherMachine.ID, otherMachine.Machines = "archive-elsewhere", []string{"m-elsewhere"} // 另一枚只限别的电脑的凭据
	removeArgs := json.RawMessage(`{"sessionId":"` + removed + `"}`)
	removeCard, err := a.agentToolCall(ctx, credential, sessiontools.Remove, removeArgs)
	removeID, _ := decodeJournalResult(removeCard)["decisionId"].(string)
	if err != nil || decodeJournalResult(removeCard)["status"] != "user_decision_required" || removeID == "" {
		t.Fatalf("remove card: %v %v", removeCard, err)
	}
	if _, ok := a.sessions.Get(removed); !ok {
		t.Fatal("remove card archived the member before the user agreed")
	}
	if _, _, err := a.finishDecision(ctx, owner, removeID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	if ap, _ := a.approvalOf(removeID); ap.Outcome == nil || ap.Outcome.Status != "applied" {
		t.Fatalf("remove outcome: %+v", ap.Outcome)
	}
	if again, err := a.agentToolCall(ctx, credential, sessiontools.Remove, removeArgs); err != nil || decodeJournalResult(again)["decisionId"] != removeID {
		t.Fatalf("repeat remove: %v %v", again, err)
	}
	for _, denied := range []agentCredential{guestCredential, otherMachine} {
		if out, err := a.agentToolCall(ctx, denied, sessiontools.Remove, removeArgs); err == nil || err.Error() != "not_found" {
			t.Fatalf("unauthorized repeat remove: %v %v", out, err)
		}
	}
	archived(removed)
	if !slices.Contains(list(owner), removed) {
		t.Fatal("member archived during the action is missing from its list")
	}

	caller := localSessionAgent(owner, host)
	// 预览之后，已结束的成员又恢复运行：卡上冻结的会话状态对不上，同意后不执行，回「情况已变」。
	staleOut, err := a.agentEndActionTool(ctx, caller, json.RawMessage(`{"summary":"预览后成员恢复运行"}`))
	staleID, _ := decodeJournalResult(staleOut)["decisionId"].(string)
	if err != nil || staleID == "" {
		t.Fatalf("stale end_action card = %v, err=%v", staleOut, err)
	}
	if err := a.sessions.Start(wire.SessionStarted{SessionID: member, MachineID: machine,
		Agent: "claude", Vendor: "claude-code", Workspace: "/home/a", StartedBy: owner}); err != nil {
		t.Fatal(err)
	}
	if resumed, _ := a.sessions.Get(member); !resumed.Running {
		t.Fatalf("member did not resume: %+v", resumed)
	}
	if _, _, err := a.finishDecision(ctx, owner, staleID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	if ap, _ := a.approvalOf(staleID); ap.Outcome == nil || ap.Outcome.Status != "failed" || ap.Outcome.Code != "preview_stale" {
		t.Fatalf("end_action after a member resumed: %+v", ap.Outcome)
	}
	if still, _, _ := a.tasks.GetTask(ctx, action); still.State != actionStateActive {
		t.Fatalf("stale end_action changed the action: %q", still.State)
	}
	if _, _, err := a.sessions.DoneDurable(member, "ok", false); err != nil {
		t.Fatal(err)
	}
	out, err := a.agentEndActionTool(ctx, caller, json.RawMessage(`{"summary":"所有记录应保留"}`))
	endID, _ := decodeJournalResult(out)["decisionId"].(string)
	if err != nil || decodeJournalResult(out)["status"] != "user_decision_required" || endID == "" {
		t.Fatalf("end_action card = %v, err=%v", out, err)
	}
	preview, _ := decodeJournalResult(out)["preview"].(map[string]any)
	var effects []struct{ SessionID, Effect string }
	raw, err := json.Marshal(preview["sessions"])
	if err != nil || json.Unmarshal(raw, &effects) != nil {
		t.Fatalf("invalid preview sessions: %s %v", raw, err)
	}
	wantEffect := map[string]string{host: "close_and_archive", member: "archive", restarted: "archive"}
	for _, effect := range effects {
		if effect.Effect != wantEffect[effect.SessionID] {
			t.Fatalf("unexpected preview row: %+v", effect)
		}
		delete(wantEffect, effect.SessionID)
	}
	if len(wantEffect) != 0 {
		t.Fatalf("preview missing effects: %v", wantEffect)
	}
	closed := make(chan struct{})
	done := mustFrame(t, wire.TypeSessionDone, wire.SessionDone{SessionID: host, Code: "ok"})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case msg := <-daemon.send:
				var kill wire.SessionKill
				if msg.json.Type == wire.TypeSessionKill && msg.json.Decode(&kill) == nil && kill.SessionID == host {
					a.handleDaemonFrame(machine, done)
					close(closed)
					return
				}
			}
		}
	}()
	if _, _, err := a.finishDecision(ctx, owner, endID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	if ap, _ := a.approvalOf(endID); ap.Outcome == nil || ap.Outcome.Status != "applied" {
		t.Fatalf("end_action outcome: %+v", ap.Outcome)
	}
	select {
	case <-closed:
	case <-time.After(4 * time.Second):
		t.Fatal("the running host never received a close command")
	}
	waitTidy(host, member, restarted)
	for _, id := range []string{host, member, former, restarted} {
		if _, ok := a.sessions.Get(id); ok {
			t.Fatalf("archived session %s is in memory", id)
		}
		archived(id)
		out, err := read(owner, sessiontools.Content, "sessionId", id)
		if err != nil {
			t.Fatalf("read %s: %v", id, err)
		}
		body := out.(map[string]any)
		conv := body["conversation"].(wire.ConversationRead)
		if body["source"] != "record" || body["archived"] != true || len(conv.Items) != 3 || (id == host && conv.Items[1].Text != hostText) {
			t.Fatalf("archive content for %s: %+v", id, body)
		}
		out, err = read(owner, sessiontools.Get, "sessionId", id)
		if err != nil || out.(map[string]any)["source"] != "relay_archived_session" || out.(map[string]any)["session"].(sessionToolView).ArchivedAt == nil {
			t.Fatalf("get archived %s: %v, err=%v", id, out, err)
		}
	}
	hostArgs := json.RawMessage(`{"sessionId":"` + host + `"}`)
	for method, source := range map[string]string{sessiontools.Get: "relay_archived_session", sessiontools.Content: "record"} {
		out, err := a.agentToolCall(ctx, credential, method, hostArgs)
		if err != nil || out.(map[string]any)["source"] != source {
			t.Fatalf("external %s for archived host: %v %v", method, out, err)
		}
		for _, denied := range []agentCredential{guestCredential, otherMachine} {
			if out, err := a.agentToolCall(ctx, denied, method, hostArgs); err == nil || err.Error() != "not_found" {
				t.Fatalf("unauthorized external %s for archived host: %v %v", method, out, err)
			}
		}
	}
	if ids := list(owner); !slices.Equal(ids, []string{former, host, restarted, member, removed}) {
		t.Fatalf("list archived: %v", ids)
	}
	for _, actor := range []string{"u-b", guest} {
		if ids := list(actor); len(ids) != 0 {
			t.Fatalf("%s can enumerate archived sessions: %v", actor, ids)
		}
		for id := range archiveIDs {
			for _, method := range []string{sessiontools.Content, sessiontools.Get} {
				if out, err := read(actor, method, "sessionId", id); err == nil || err.Error() != "not_found" {
					t.Fatalf("%s used %s on %s: %v %v", actor, method, id, out, err)
				}
			}
		}
	}
	task, found, err := a.tasks.GetTask(ctx, action)
	if err != nil || !found || task.EndedAt == nil {
		t.Fatalf("action did not end: %+v %v", task, err)
	}
	for _, id := range []string{host, member, restarted} {
		if !slices.Contains(decodeTaskRecordDoc(task.Record).TidyReleased, id) {
			t.Fatalf("%s is missing from tidyReleased: %s", id, task.Record)
		}
	}
	web := coreLifecycleRouter(a, Identity{Actor: owner, Kind: credentialWeb})
	reply := lifecycleRequest(web, http.MethodGet, "/v1/tasks/"+action, nil)
	var record taskRecordView
	if reply.Code != http.StatusOK || json.Unmarshal(reply.Body.Bytes(), &record) != nil || record.MainSessionID != host || len(record.Members) != len(archiveIDs) {
		t.Fatalf("action record: %d %s", reply.Code, reply.Body.String())
	}
	for _, m := range record.Members {
		if m.ArchiveID == "" || m.ArchiveID != archiveIDs[m.SessionID] {
			t.Fatalf("member missing its archive: %+v", m)
		}
	}
	view := fakeWebConn(owner, false)
	a.serveRecordSnapshot(t.Context(), view, wire.ConvSnapshotRequest{SessionID: host, RequestID: "web-record", Record: true})
	select {
	case msg := <-view.send:
		frame := msg.json
		var snap wire.ConvSnapshot
		if frame.Type != wire.TypeConvSnapshot || frame.Decode(&snap) != nil || len(snap.Items) != 3 || snap.Items[1].Text != hostText {
			t.Fatalf("web record snapshot = %+v", snap)
		}
	default:
		t.Fatal("web record snapshot was not delivered")
	}
	if events, err := a.sessions.repo.LoadEvents(removed, 0, 20); err != nil || len(events) == 0 {
		t.Fatalf("archived session must retain events before web deletion: %d %v", len(events), err)
	}
	if reply := lifecycleRequest(web, http.MethodDelete, "/v1/sessions/"+removed, nil); reply.Code != http.StatusOK {
		t.Fatalf("delete archived session: %d %s", reply.Code, reply.Body.String())
	}
	if _, found, err := a.sessions.GetArchived(ctx, removed); err != nil || found || slices.Contains(list(owner), removed) {
		t.Fatalf("deleted archived session remains visible: %t %v", found, err)
	}
	if events, err := a.sessions.repo.LoadEvents(removed, 0, 20); err != nil || len(events) != 0 {
		t.Fatalf("deleted archived session retains events: %d %v", len(events), err)
	}
	drain(daemon)
	a.handleDaemonFrame(machine, mustFrame(t, wire.TypeSessionStarted, wire.SessionStarted{
		SessionID: restarted, MachineID: machine, Agent: "claude", Vendor: "claude-code", Workspace: "/home/a", StartedBy: owner,
	}))
	if _, ok := a.sessions.Get(restarted); ok {
		t.Fatal("daemon restored an archived session to memory")
	}
	archived(restarted)
	frame, ok := nextRouted(daemon)
	var kill wire.SessionKill
	if !ok || frame.Type != wire.TypeSessionKill || frame.Decode(&kill) != nil || kill.SessionID != restarted {
		t.Fatalf("archived session reattach did not receive kill: %v", frame)
	}
}

func TestMysqlArchivedSessionsStayOutOfMemoryAndListByTask(t *testing.T) {
	pg, closeDB := openTestMySQL(t, requireMySQLDSN(t))
	t.Cleanup(closeDB)
	ctx := dbpolicytest.FixtureContext(t.Context())
	const id, taskID, owner = "s_mysql_archive", "tk_mysql_archive", "u-a"
	now := time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)
	repo := NewMysqlSessionRepo(pg)
	store := NewSessionStore(10, repo)
	seed := []struct {
		query string
		args  []any
	}{
		{`INSERT INTO sessions (id,machine_id,workspace,running,phase,started_at,ended_at,updated_at,task_id) VALUES (?,?,?,0,'ended',?,?,?,?)`, []any{id, "m-a", "/home/a", now, now, now, taskID}},
		{`INSERT INTO session_events (session_id,seq,type,payload,at) VALUES (?,1,'session.done','{}',?)`, []any{id, now}},
		{`INSERT INTO session_deliveries (owner,recipient,session_id,delivery_id,source,text_hash,text,state,created_at,updated_at) VALUES (?,?,?,'delivery-1','user',REPEAT('0',64),'fixture','delivered',?,?)`, []any{owner, owner, id, now, now}},
		{`INSERT INTO session_drafts (owner,session_id,text,rev,updated_at) VALUES (?,?,'fixture',1,?)`, []any{owner, id, now}},
	}
	for _, fixture := range seed {
		if _, err := pg.db.ExecContext(ctx, fixture.query, fixture.args...); err != nil {
			t.Fatal(err)
		}
	}
	count := func(table string) int {
		t.Helper()
		var n int
		if err := pg.db.QueryRowContext(ctx, fmt.Sprintf("SELECT COUNT(*) FROM %s WHERE session_id=?", table), id).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	tables := []string{"session_events", "session_deliveries", "session_drafts"}
	for _, table := range tables {
		if n := count(table); n != 1 {
			t.Fatalf("fixture for %s has %d rows, want 1", table, n)
		}
	}
	if err := store.Hydrate(); err != nil {
		t.Fatal(err)
	}
	if changed, err := store.ArchiveEndedDurable(id); err != nil || !changed {
		t.Fatalf("archive session = %t, err=%v", changed, err)
	}
	for _, table := range tables {
		if n := count(table); n != 1 {
			t.Fatalf("archive changed %s row count to %d", table, n)
		}
	}
	restarted := NewSessionStore(10, NewMysqlSessionRepo(pg))
	if err := restarted.Hydrate(); err != nil {
		t.Fatal(err)
	}
	if _, ok := restarted.Get(id); ok {
		t.Fatal("Hydrate reloaded an archived session")
	}
	rows, err := restarted.ListArchivedByTask(ctx, taskID, "", 10)
	if err != nil || len(rows) != 1 || rows[0].ID != id || rows[0].ArchivedAt == nil || rows[0].Running || rows[0].Phase != wire.PhaseEnded {
		t.Fatalf("ListArchivedByTask = %+v, err=%v", rows, err)
	}
}
