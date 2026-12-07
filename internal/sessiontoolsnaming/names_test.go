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

	if got, form := sessiontools.Resolve("kite_read_review_image"); got != sessiontools.ReadReviewImage || form != sessiontools.FormCanonical {
		t.Fatalf("review image name %s %v", got, form)
	}
	for _, tc := range []struct {
		in, canonical string
		form          sessiontools.NameForm
	}{
		{"kite_list_sessions", "kite_list_sessions", sessiontools.FormCanonical},
		{"list_sessions", "kite_list_sessions", sessiontools.FormLegacyBare},
		{"lumenlan.kite.list_sessions", "kite_list_sessions", sessiontools.FormLegacyKite},
		{"kite_remote_shell", "kite_run_remote_shell", sessiontools.FormLegacyKite},
		{"kite_get_review", "kite_get_decision", sessiontools.FormLegacyKite},
	} {
		got, form := sessiontools.Resolve(tc.in)
		if got != tc.canonical || form != tc.form {
			t.Errorf("Resolve(%q)=(%q,%v)", tc.in, got, form)
		}
	}
	for _, in := range []string{"kite_list_sessions", "list_sessions"} {
		got, err := sessiontools.NormalizeCall(in)
		if err != nil || got != sessiontools.List {
			t.Fatalf("%s: %s %v", in, got, err)
		}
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
