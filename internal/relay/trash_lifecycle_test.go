package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestArchiveTrashWithoutCloud(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	cfg := &Config{SessionArchiveLocalDir: t.TempDir(), DevAllowNoWebAuth: true}
	a := newAppWithBundle(cfg, zap.NewNop(), AppDeps{DB: pg, Archive: NewMysqlArchiveRepo(pg)}, nil)
	if a.storage.kinds != nil {
		t.Fatal("core-only bundle registered platform storage")
	}
	const owner = "core-trash-test"
	row := SessionArchive{ID: storageNewID("arch_"), AccountID: owner, MachineID: "m1", SessionID: storageNewID("s_"), Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	row.KeyMD = archiveKey(owner, row.MachineID, row.SessionID, archiveExtMD)
	if err := a.archiveStore.Put(ctx, row.KeyMD, []byte("archive body"), "text/markdown"); err != nil {
		t.Fatal(err)
	}
	if err := a.archiveRepo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	web := router.Group("/v1", a.auditContext(), a.webAuth())
	web.DELETE("/archives/:id", a.deleteSessionArchive)
	web.POST("/decisions/:id/answer", a.postDecisionAnswer)
	call := func(method, path, body string) []byte {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("X-Kite-User", owner)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != 200 {
			t.Fatalf("%s %s: %d %s", method, path, res.Code, res.Body.String())
		}
		return res.Body.Bytes()
	}
	verify := func(state string, present bool) {
		t.Helper()
		var got string
		if err := pg.db.QueryRowContext(ctx, "SELECT state FROM session_archives WHERE account_id=? AND id=?", owner, row.ID).Scan(&got); err != nil || got != state {
			t.Fatalf("archive state %q, want %q: %v", got, state, err)
		}
		head, err := a.archiveStore.(storageHeadStore).Head(ctx, row.KeyMD)
		if err != nil || head.Present != present {
			t.Fatalf("object present=%v, want %v: %v", head.Present, present, err)
		}
	}
	var ticket storageCleanup
	if err := json.Unmarshal(call("DELETE", "/v1/archives/"+row.ID, ""), &ticket); err != nil || ticket.State != "previewed" {
		t.Fatalf("preview %q: %v", ticket.State, err)
	}
	verify("active", true)
	call("POST", "/v1/decisions/"+ticket.ID+"/answer", `{"answer":"confirm","idempotencyKey":"core-trash-confirm"}`)
	verify("trashed", true)
	if _, err := pg.db.ExecContext(ctx, "UPDATE session_archives SET purge_after=UTC_TIMESTAMP(6)-INTERVAL 1 SECOND WHERE id=?", row.ID); err != nil {
		t.Fatal(err)
	}
	for _, job := range a.sbJobs() {
		if job.Spec.Name == "sb.storage.files" {
			if ready, err := job.Spec.Probe(ctx); err != nil || !ready {
				t.Fatalf("expiry ready=%t: %v", ready, err)
			}
			if _, err := job.Run(ctx); err != nil {
				t.Fatal(err)
			}
			verify("purged", false)
			return
		}
	}
	t.Fatal("missing sb.storage.files")
}

func TestActionFileTrashFreesDossierAndRestoreRechecks(t *testing.T) {
	old := dossierBaseBytes
	dossierBaseBytes = 1 << 20
	t.Cleanup(func() { dossierBaseBytes = old })
	pg, ctx := historyTestMySQL(t)
	cfg := &Config{SessionArchiveLocalDir: t.TempDir(), DevAllowNoWebAuth: true}
	a := newAppWithBundle(cfg, zap.NewNop(), AppDeps{DB: pg, Archive: NewMysqlArchiveRepo(pg),
		AgentTasks: NewMysqlAgentTaskStore(pg), ActionDossier: NewMysqlActionDossierStore(pg),
		AgentDecisions: NewMysqlAgentDecisionStore(pg), AgentEvents: NewMysqlAgentEventLog(pg)}, nil)
	const owner, codename = "userA", "档案回收恢复"
	id := seedCodenameTask(t, a, codename)
	caller := agentCredential{ID: "session:sLead", Owner: owner, Source: "session", Scopes: agentScopes}
	call := func(tool string, args any) (any, error) {
		t.Helper()
		raw, err := json.Marshal(args)
		if err != nil {
			t.Fatal(err)
		}
		return a.agentToolCall(ctx, caller, tool, raw)
	}
	put := func(path, content, wantError string) ext.DossierUsage {
		t.Helper()
		out, err := call(sessiontools.PutActionDoc, map[string]any{"actionId": id, "path": path, "content": content})
		if wantError != "" && err != nil && err.Error() == wantError {
			return ext.DossierUsage{}
		}
		if err != nil || wantError != "" {
			t.Fatalf("write %s, want %q: %s", path, wantError, mcpErrorText(err))
		}
		return out.(map[string]any)["dossier"].(ext.DossierUsage)
	}
	router := gin.New()
	web := router.Group("/v1", a.auditContext(), a.webAuth())
	web.GET("/decisions", a.getDecisions)
	web.POST("/decisions/:id/answer", a.postDecisionAnswer)
	httpCall := func(method, path, body string) string {
		t.Helper()
		req := httptest.NewRequest(method, path, strings.NewReader(body)).WithContext(ctx)
		req.Header.Set("X-Kite-User", owner)
		req.Header.Set("Content-Type", "application/json")
		res := httptest.NewRecorder()
		router.ServeHTTP(res, req)
		if res.Code != 200 {
			t.Fatalf("%s %s: HTTP %d %s", method, path, res.Code, res.Body.String())
		}
		return res.Body.String()
	}
	preview := func(items []storageSelection) storageCleanup {
		t.Helper()
		out, err := call("kite_preview_storage_cleanup", storageArgs{Items: items, Mode: "trash"})
		if err != nil {
			t.Fatal(err)
		}
		ticket := out.(storageCleanup)
		raw, err := json.Marshal(ticket)
		if err != nil || json.Unmarshal(raw, &ticket) != nil || ticket.State != "awaiting_user" ||
			ticket.ExpiresAt.Sub(ticket.CreatedAt) != 24*time.Hour || !slices.EqualFunc(ticket.Selections, items, func(a, b storageSelection) bool {
			return a.Kind == b.Kind && a.ActionID == b.ActionID && a.Path == b.Path && slices.Equal(a.Versions, b.Versions)
		}) {
			t.Fatalf("agent ticket TTL or selections: %s (%v)", raw, err)
		}
		if n := decisionNotices(t, a, owner, ticket.ID); n != 1 {
			t.Fatalf("cleanup card sent %d notices", n)
		}
		return ticket
	}
	confirm := func(ticket storageCleanup, key string) {
		t.Helper()
		httpCall("POST", "/v1/decisions/"+ticket.ID+"/answer", `{"answer":"confirm","idempotencyKey":"`+key+`"}`)
	}
	const history = "报告/A/历史.md"
	for _, body := range []string{"版本一", "版本二", "版本三", "版本四"} {
		put(history, body, "")
	}
	if err := a.storage.backfillStorageTaskRefs(ctx, owner, id); err != nil {
		t.Fatal(err)
	}
	confirm(preview([]storageSelection{{Kind: "action_file_versions", ActionID: id, Path: history, Versions: []int{2}}}), "trash-history-2")
	textBytes := func(n int) string { return strings.Repeat("文", n/3) + strings.Repeat(" ", n%3) }
	const oldFile, newFile, extraFile = "证据/旧截图.bin", "证据/新截图.bin", "证据/追加日志.bin"
	const small = "报告/A/临时.md"
	usage := put(oldFile, textBytes(512<<10), "")
	reference := actionFileLink(id, history, 3) + "\n"
	put("证据/演练.txt", reference+textBytes(int((1<<20)-usage.UsedBytes)-len(reference)), "")
	put(small, "临时报告", "")
	put(newFile, textBytes(512<<10), "dossier_full")
	items := []storageSelection{{Kind: "action_file", ActionID: id, Path: oldFile}, {Kind: "action_file", ActionID: id, Path: small}}
	ticket := preview(items)
	inbox := httpCall("GET", "/v1/decisions?kind=storage_cleanup", "")
	if !strings.Contains(inbox, `"storageCleanup":{"id":"`+ticket.ID+`"`) || strings.Contains(inbox, `"StorageCleanup":`) {
		t.Fatalf("cleanup decision did not carry the canonical field: %s", inbox)
	}
	confirm(ticket, "trash-for-dossier")
	put(newFile, textBytes(512<<10), "")
	if _, err := call("kite_restore_storage_items", storageArgs{Items: items, IdempotencyKey: "restore-full-dossier"}); err == nil {
		t.Fatal("restored files into a full dossier")
	} else {
		var full *storageFileError
		if !errors.As(err, &full) || full.Code != "dossier_full" || full.Fields["actionId"] != id || full.Fields["codename"] != codename ||
			full.Fields["usedBytes"] != int64(1<<20) || full.Fields["limitBytes"] != int64(1<<20) || full.Fields["needBytes"] != int64(512<<10) {
			t.Fatalf("restore failure details: %#v", err)
		}
	}
	trash, err := call("kite_list_storage_trash", storageArgs{ActionID: id})
	if err != nil || len(trash.(storageFilePage).Files) != 3 {
		t.Fatalf("restore failure changed the trash: %v %v", trash, err)
	}
	out, err := a.storageOperation(ctx, owner, "user", owner, "kite_preview_storage_cleanup",
		storageArgs{Mode: "trash", Items: []storageSelection{{Kind: "action_file", ActionID: id, Path: newFile}}})
	if err != nil || out.(storageCleanup).ExpiresAt.Sub(out.(storageCleanup).CreatedAt) != 30*time.Minute || out.(storageCleanup).State != "previewed" {
		t.Fatalf("user ticket TTL or state: %v %v", out, err)
	}
	a.storage.kinds = &ext.TrashExtensions{ListSystemObjects: func(context.Context, string, string, string) ([]ext.StorageListFile, error) {
		return []ext.StorageListFile{{StorageFileItem: ext.StorageFileItem{Kind: "hosted_run_output", Path: "系统产物", Bytes: 2 << 20}}}, nil
	}}
	out, err = call("kite_list_storage_files", storageArgs{Group: "action_files", ActionID: id, Sort: "size"})
	a.storage.kinds = nil
	if err != nil {
		t.Fatal(err)
	}
	page := out.(storageFilePage)
	if len(page.Folders) != 0 || len(page.Files) != 4 || page.NextAfter != "" || page.Files[0].Path != newFile {
		t.Fatalf("size list: %+v", page)
	}
	index := slices.IndexFunc(page.Files, func(f storageListFile) bool { return f.Path == history })
	if index >= 0 && slices.Contains(page.Files[index].OldVersions, 3) {
		t.Fatal("referenced old version is selectable")
	}
	if index < 0 || !slices.Equal(page.Files[index].OldVersions, []int{1}) || page.Files[index].OldBytes != int64(len("版本一")) {
		t.Fatalf("eligible old versions: %+v", page)
	}
	put(extraFile, textBytes(512<<10), "dossier_full")
	out, err = call(sessiontools.RequestDossierExpansion, map[string]any{"actionId": id, "reason": "补齐演练日志"})
	if err != nil {
		t.Fatal(err)
	}
	card := out.(map[string]any)["decisionId"].(string)
	httpCall("POST", "/v1/decisions/"+card+"/answer", `{"answer":"dossier_expand.approve"}`)
	if usage := put(extraFile, textBytes(512<<10), ""); usage.LimitBytes != 2<<20 || usage.State != "ok" {
		t.Fatalf("MySQL write did not use the approved limit: %+v", usage)
	}
	// Every key the tool allows restores once, however many bytes it takes.
	long := strings.Repeat("长", 159)
	restore := func(key string, item storageSelection) (string, string) {
		t.Helper()
		out, err := call("kite_restore_storage_items", storageArgs{Items: []storageSelection{item}, IdempotencyKey: key})
		if err != nil {
			var refused *storageFileError
			if !errors.As(err, &refused) {
				t.Fatalf("restore: %v", err)
			}
			return "", refused.Code
		}
		raw, err := json.Marshal(out)
		if err != nil {
			t.Fatal(err)
		}
		return string(raw), ""
	}
	version := storageSelection{Kind: "action_file_versions", ActionID: id, Path: history, Versions: []int{2}}
	first, code := restore(long+"甲", items[1])
	if code != "" {
		t.Fatalf("160-character key: %s", code)
	}
	if again, code := restore(long+"甲", items[1]); code != "" || again != first {
		t.Fatalf("retry is another restore: %s %s != %s", code, again, first)
	}
	if _, code := restore(long+"甲", version); code != "storage_idempotency_conflict" {
		t.Fatalf("one key took two requests: %q", code)
	}
	if _, code := restore(long+"乙", version); code != "" {
		t.Fatalf("a key differing only at its end collided: %s", code)
	}
	if _, code := restore(long+"甲乙", version); code != "storage_invalid_request" {
		t.Fatalf("161-character key: %q", code)
	}
}
