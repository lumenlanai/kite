package opscatalog_test

import (
	"slices"
	"testing"

	"github.com/lumenlanai/kite/internal/relay/opscatalog"
	"github.com/lumenlanai/kite/internal/relay/opsconn"
)

func TestCatalogValidates(t *testing.T) {
	entries, err := opscatalog.Load()
	if err != nil {
		t.Fatal(err)
	}
	if err := entries.Validate(opsconn.Installed); err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, entry := range entries {
		ids = append(ids, entry.ID)
		if entry.Probe == "" || !slices.Contains(entry.Provides, "activity") {
			t.Fatalf("%s has no probe or activity", entry.ID)
		}
		if entry.ID == "postmark" {
			if _, exists := entry.Tool("get_bounce_stats"); exists {
				t.Fatal("account-token connection exposed a server-token tool")
			}
		}
	}
	slices.Sort(ids)
	if !slices.Equal(ids, []string{"aliyun", "cloudflare", "github", "postmark", "volcengine"}) {
		t.Fatalf("catalog services: %v", ids)
	}
	entry, _ := entries.Find("aliyun")
	var changed bool
	for i, tool := range entry.Tools {
		if tool.Name == "start_server" {
			if tool.PreviewTool != "preview_start_server" || tool.Risk != "cost" {
				t.Fatal("start server has no cost preview")
			}
			entry.Tools[i].PreviewTool = ""
			changed = true
		}
	}
	if !changed || entries.Validate(opsconn.Installed) == nil {
		t.Fatal("accepted a cost operation without a read-only preview")
	}
}
