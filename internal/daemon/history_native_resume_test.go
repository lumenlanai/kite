package daemon

import (
	"bytes"
	"compress/gzip"
	"encoding/json"
	"flag"
	"io"
	"os"
	"path/filepath"
	"reflect"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// A native identity can arrive after the TUI has already selected another thread.
// Keep the Kite session, rebuild from that exact native thread, then tail it once.
func TestResumedNativeConversationBackfillsHistory(t *testing.T) {
	home := t.TempDir()
	t.Setenv("CODEX_HOME", home)
	workspace := t.TempDir()
	day := filepath.Join(home, "sessions", "2026", "09", "01")
	if err := os.MkdirAll(day, 0o700); err != nil {
		t.Fatal(err)
	}
	write := func(id string, items bool) string {
		t.Helper()
		meta, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": workspace, "originator": "origin:" + id, "cli_version": "0.166.0", "thread_source": "user"}})
		data := append(meta, '\n')
		if items {
			data = append(data, []byte(`{"type":"event_msg","payload":{"type":"task_started","turn_id":"native-turn"}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"native-turn","item":{"id":"native-u1","type":"UserMessage","content":[{"type":"text","text":"原生历史里的问题"}]}}}
{"type":"event_msg","payload":{"type":"item_completed","turn_id":"native-turn","item":{"id":"native-a1","type":"AgentMessage","content":[{"type":"text","text":"原生历史里的回答"}]}}}
{"type":"event_msg","payload":{"type":"task_complete","turn_id":"native-turn"}}
`)...)
		}
		path := filepath.Join(day, "rollout-2026-09-01T01-00-00-"+id+".jsonl")
		if err := os.WriteFile(path, data, 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	oldID := "11111111-1111-4111-8111-111111111111"
	nativeID := "22222222-2222-4222-8222-222222222222"
	oldPath, nativePath := write(oldID, false), write(nativeID, true)
	sup, _ := hardeningSup(t)
	s := &ptySession{sessionID: "native-resume", resumed: true, workspace: workspace, sup: sup, convVendor: convproj.VendorCodex}
	s.convProj = convproj.New(convproj.Options{SessionID: s.sessionID, Vendor: convproj.VendorCodex})
	sup.sessions[s.sessionID] = s
	defer func() {
		sup.mu.Lock()
		delete(sup.sessions, s.sessionID)
		delete(sup.sessMeta, s.sessionID)
		sup.mu.Unlock()
	}()
	sup.sessMeta[s.sessionID] = sessionMeta{vendor: "codex", workspace: workspace, archiveID: oldID}
	tail := &codexPanelTailer{sup: sup, sess: s, sessionID: s.sessionID, workspace: workspace, root: oldPath, nativeTail: nativeTail{path: oldPath}, state: newCodexPanelState()}
	t.Cleanup(tail.releaseAllClaims)
	// The identity is supplied by the authenticated session path, never cwd/mtime.
	meta := sup.sessMeta[s.sessionID]
	meta.archiveID = nativeID
	sup.sessMeta[s.sessionID] = meta
	tail.checkRollover()
	tail.drainAndEmit()
	snap, ok := sup.ConversationSnapshot(s.sessionID)
	if !ok || len(snap.Items) != 3 {
		t.Fatalf("续接后条目数=%d，期望历史的轮、问题、回答共 3 条", len(snap.Items))
	}
	if snap.Items[1].Text != "原生历史里的问题" || snap.Items[2].Text != "原生历史里的回答" {
		t.Fatalf("未回放原生历史：%+v", snap.Items)
	}
	if tail.path != nativePath {
		t.Fatal("没有绑定已确认的原生编号")
	}
	// Repeated discovery and rereading the same native item IDs must not duplicate.
	tail.checkRollover()
	tail.drainAndEmit()
	again, _ := sup.ConversationSnapshot(s.sessionID)
	if !reflect.DeepEqual(again.Items, snap.Items) {
		t.Fatal("重复回放改变了条目序列")
	}
	// The same reader backs the Web snapshot request and in-process MCP read.
	web := s.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: s.sessionID})
	if !reflect.DeepEqual(web.Items, snap.Items) {
		t.Fatal("网页与 MCP 取到的历史不同")
	}
	// Append a live item, preserving the old item IDs and their order.
	f, err := os.OpenFile(nativePath, os.O_APPEND|os.O_WRONLY, 0)
	if err != nil {
		t.Fatal(err)
	}
	_, err = f.WriteString(`{"timestamp":"2026-11-05T00:00:00Z","type":"event_msg","payload":{"type":"item_completed","turn_id":"native-turn","item":{"id":"native-a2","type":"AgentMessage","content":[{"type":"text","text":"续接后的新回复"}]}}}` + "\n")
	closeErr := f.Close()
	if err != nil || closeErr != nil {
		t.Fatalf("追加实时记录：%v / %v", err, closeErr)
	}
	tail.drainAndEmit()
	s.flushConvLines(true)
	live, _ := sup.ConversationSnapshot(s.sessionID)
	if len(live.Items) != 4 || live.Items[3].Text != "续接后的新回复" {
		t.Fatalf("补齐历史后没有接上实时：%+v", live.Items)
	}
	if !reflect.DeepEqual(live.Items[:3], snap.Items) {
		t.Fatal("接实时时旧条目被重复或改写")
	}
	// An unreadable new identity must not resurrect the former origin-bound
	// thread, and the empty replacement must carry an explicit explanation.
	meta.archiveID = "33333333-3333-4333-8333-333333333333"
	sup.sessMeta[s.sessionID] = meta
	tail.origin = "origin:" + oldID
	tail.spawnedAt = time.Date(2026, 9, 1, 1, 0, 0, 0, time.UTC)
	tail.checkRollover()
	tail.locate()
	unavailable, _ := sup.ConversationSnapshot(s.sessionID)
	if len(unavailable.Items) != 0 || unavailable.Support.Reason != "native_history_unavailable" || tail.path != "" {
		t.Fatalf("原生记录不可读时误用了旧线程或静默空白：%+v, path=%q", unavailable, tail.path)
	}
}

var updateEmptyConversationFixtures = flag.Bool("update-empty-conv", false, "export the daemon empty conversation fixtures")

func TestNativeConversationWithoutBindingExplainsMissingHistory(t *testing.T) {
	t.Setenv("CODEX_HOME", t.TempDir())
	sup, _ := hardeningSup(t)
	sup.cfg.Archive = true
	uploaded := make(chan []byte, 2)
	sup.recordUpload = func(_ string, data []byte) error { uploaded <- data; return nil }
	sup.archiveUpload = func(_ string, _ int, _ string, _ []byte) error {
		t.Error("empty conversation must not invent an archive")
		return nil
	}
	s := &ptySession{sessionID: "codex-new-empty", convVendor: convproj.VendorCodex, sup: sup}
	s.convProj = convproj.New(convproj.Options{SessionID: s.sessionID, Vendor: convproj.VendorCodex})
	snap := s.conversationSnapshot(wire.ConvSnapshotRequest{})
	if !snap.Support.Supported || snap.Support.Reason != "" || len(snap.Items) != 0 {
		t.Fatalf("new empty conversation must have an ordinary empty snapshot: %+v", snap)
	}
	snap.Epoch = "empty-conversation-fixture"
	snapshotJSON, err := json.MarshalIndent(snap, "", "  ")
	if err != nil {
		t.Fatal(err)
	}
	s.resumed = true
	resumed := s.conversationSnapshot(wire.ConvSnapshotRequest{})
	if resumed.Support.Reason != wire.ConvReasonNativeHistoryUnavailable {
		t.Fatalf("resume must explain missing history: %+v", resumed)
	}
	s.resumed = false
	// Exercise the no-projection exit too: no utterances still produce a complete record.
	s.convProj = nil
	meta := sessionMeta{vendor: "codex", workspace: t.TempDir(), spawnedAt: time.Now()}
	sup.sessMeta[s.sessionID] = meta
	sup.archiveSessionAsync(s.sessionID, s.recordPayload(meta))
	var gz []byte
	select {
	case gz = <-uploaded:
	case <-time.After(time.Second):
		t.Fatal("no empty record uploaded when rollout is absent")
	}
	// A known native ID whose source never appeared must also upload the empty projection.
	if result := sup.doArchiveSession(s.sessionID, meta.workspace, "11111111-1111-4111-8111-111111111111", "codex", gz); result != archiveNoSource {
		t.Fatalf("missing source result=%v", result)
	}
	select {
	case <-uploaded:
	case <-time.After(time.Second):
		t.Fatal("known native ID without source lost empty record")
	}

	gr, err := gzip.NewReader(bytes.NewReader(gz))
	if err != nil {
		t.Fatal(err)
	}
	raw, err := io.ReadAll(gr)
	if err != nil {
		t.Fatal(err)
	}
	if err := gr.Close(); err != nil {
		t.Fatal(err)
	}
	var rec wire.ConvRecord
	if err := json.Unmarshal(raw, &rec); err != nil {
		t.Fatal(err)
	}
	if rec.Schema != wire.ConvRecordSchema || !rec.Complete || len(rec.Items) != 0 || rec.Counts != (wire.ConvRecordCounts{}) {
		t.Fatalf("invalid empty record: %+v", rec)
	}
	// Normalize the sole wall-clock field before exporting, then gzip the real projection record.
	rec.EndedAt = 1794448800000
	rec.Workspace = "/workspace"
	raw, err = json.Marshal(rec)
	if err != nil {
		t.Fatal(err)
	}
	gz, err = gzipBytes(raw)
	if err != nil {
		t.Fatal(err)
	}
	fixtures := "../../web/src/components/chat/__fixtures__"
	for name, data := range map[string][]byte{"codex-new-empty-snapshot.json": append(snapshotJSON, '\n'), "codex-new-empty-record.json.gz": gz} {
		path := filepath.Join(fixtures, name)
		if *updateEmptyConversationFixtures {
			if err := os.MkdirAll(fixtures, 0755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, data, 0644); err != nil {
				t.Fatal(err)
			}
		} else {
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(want, data) {
				t.Fatalf("fixture drift: %s", name)
			}
		}
	}
}
