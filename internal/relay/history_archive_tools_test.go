package relay

import (
	"encoding/json"
	"os"
	"reflect"
	"testing"
	"time"
)

// The four public archive tools keep their own contract while history adds a
// separate conversation view. Golden values come from the unchanged archive
// tool implementation, with only the generated marking time normalized.
func TestArchiveToolsUnchanged(t *testing.T) {
	pg, ctx := historyTestMySQL(t)
	a, _ := historyRecordApp(t)
	a.db = pg
	a.archiveRepo = NewMysqlArchiveRepo(pg)
	row := SessionArchive{ID: "arch_xkg_golden", AccountID: "u-record", MachineID: "m-record", SessionID: "s-record", Title: "黄金回归", Vendor: "claude-code", Workspace: "/w", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Date(2026, 11, 1, 12, 0, 0, 0, time.UTC), KeyMD: "kite/u/u-record/sessions/m-record/s-record/transcript.md", RawSize: 37}
	if err := a.archiveRepo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := a.archiveStore.Put(ctx, row.KeyMD, []byte("黄金回归正文\n第二行内容\n"), "text/markdown"); err != nil {
		t.Fatal(err)
	}
	outputs := map[string]any{}
	var err error
	if outputs["list"], err = a.archiveListTool(ctx, row.AccountID, json.RawMessage(`{"withGroups":true}`)); err != nil {
		t.Fatal(err)
	}
	if outputs["search"], err = a.archiveSearchTool(ctx, row.AccountID, row.SessionID, json.RawMessage(`{"query":"黄金"}`)); err != nil {
		t.Fatal(err)
	}
	if outputs["read"], err = a.archiveReadTool(ctx, row.AccountID, row.SessionID, json.RawMessage(`{"id":"arch_xkg_golden","limit":16384}`)); err != nil {
		t.Fatal(err)
	}
	if outputs["mark"], err = a.archiveMarkDigestedTool(ctx, row.AccountID, row.SessionID, json.RawMessage(`{"ids":["arch_xkg_golden","missing"]}`)); err != nil {
		t.Fatal(err)
	}
	mark := outputs["mark"].(map[string]any)
	if _, err = time.Parse(time.RFC3339, mark["digestedAt"].(string)); err != nil {
		t.Fatal(err)
	}
	mark["digestedAt"] = "<RFC3339>"
	raw, err := json.Marshal(outputs)
	if err != nil {
		t.Fatal(err)
	}
	golden, err := os.ReadFile("testdata/history/archive-tools.json")
	if err != nil {
		t.Fatal(err)
	}
	var got, want any
	if err = json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if err = json.Unmarshal(golden, &want); err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("archive tool golden differs; ACTUAL_ARCHIVE_TOOLS=%s", raw)
	}
}
