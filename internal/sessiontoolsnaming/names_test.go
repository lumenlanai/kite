package sessiontoolsnaming_test

import (
	"errors"
	"testing"

	sessiontools "github.com/lumenlanai/kite/mcptools"
)

func TestToolNameFormsResolveToCanonical(t *testing.T) {
	foundReviewImage := false
	for _, tool := range sessiontools.LoopTools(false) {
		if tool.Name == sessiontools.ReadReviewImage {
			foundReviewImage = tool.Annotations != nil && tool.Annotations.ReadOnlyHint
		}
	}
	if !foundReviewImage || sessiontools.LoopMethod(sessiontools.ReadReviewImage) != sessiontools.MethodReadReviewImage || sessiontools.LoopToolForMethod(sessiontools.MethodReadReviewImage) != sessiontools.ReadReviewImage {
		t.Fatal("review image tool registry or method missing")
	}

	extra := sessiontools.ToolRenames{"plugin_old": "plugin_new"}
	for _, tc := range []struct {
		in, name, message string
		form              sessiontools.NameForm
	}{
		{"kite_list_sessions", sessiontools.List, "", sessiontools.FormCanonical},
		{"kite_read_review_image", sessiontools.ReadReviewImage, "", sessiontools.FormCanonical},
		{"list_sessions", "", "unknown_tool", sessiontools.FormUnknown},
		{"no_such_probe", "", "unknown_tool", sessiontools.FormUnknown}, {"", "", "unknown_tool", sessiontools.FormUnknown},
		{"lumenlan.kite.list_sessions", sessiontools.List, "mcp.tool_renamed: use kite_list_sessions", sessiontools.FormLegacyKite},
		{"kite_remote_shell", "kite_run_remote_shell", "mcp.tool_renamed: use kite_run_remote_shell", sessiontools.FormLegacyKite},
		{"kite_get_review", "kite_get_decision", "mcp.tool_renamed: use kite_get_decision", sessiontools.FormLegacyKite},
		{"memory_write", sessiontools.MemoryWrite, "mcp.tool_renamed: use kite_write_memory", sessiontools.FormLegacyKite},
	} {
		if got, form := sessiontools.Resolve(tc.in); got != tc.name || form != tc.form {
			t.Errorf("Resolve(%q)=(%q,%v)", tc.in, got, form)
		}
		for _, normalize := range []func(string) (string, error){sessiontools.NormalizeCall, extra.NormalizeCall} {
			got, err := normalize(tc.in)
			if tc.message == "" && (got != tc.name || err != nil) || tc.message != "" && (got != "" || err == nil || err.Error() != tc.message) {
				t.Errorf("NormalizeCall(%q)=(%q,%v)", tc.in, got, err)
			}
		}
	}
	var renamed *sessiontools.RenamedToolError
	if got, err := extra.NormalizeCall("plugin_old"); got != "" || !errors.As(err, &renamed) || renamed.Use != "kite_plugin_new" {
		t.Fatalf("plugin rename: %q %v", got, err)
	}
	if sessiontools.Canonical("list_sessions") != sessiontools.List || sessiontools.DisplayName("list_sessions") != "mcp__lumenlan__kite_list_sessions" ||
		sessiontools.Canonical("") != "" || sessiontools.DisplayName("") != "mcp__lumenlan__" {
		t.Fatal("internal name construction changed")
	}
}
func TestLegacyKiteNamesRejectedWithReplacement(t *testing.T) {
	for _, tool := range sessiontools.ReleaseTools() {
		method, err := sessiontools.NormalizeCall(sessiontools.LoopMethod(tool.Name))
		if err != nil || sessiontools.LoopToolForMethod(method) != tool.Name {
			t.Fatalf("release tool forwarding %s -> %s: %v", tool.Name, method, err)
		}
	}
	for _, tc := range []struct{ old, use string }{
		{"kite_remote_shell", "kite_run_remote_shell"},
		{"kite_memory_search", "kite_search_memory"},
		{"kite_release_status", "kite_get_release_status"},
		{"kite_get_review", "kite_get_decision"},
		{"lumenlan.kite.list_sessions", "kite_list_sessions"},
	} {
		_, err := sessiontools.NormalizeCall(tc.old)
		var renamed *sessiontools.RenamedToolError
		if !errors.As(err, &renamed) || renamed.Use != tc.use {
			t.Fatalf("%s: %v", tc.old, err)
		}
	}
}
