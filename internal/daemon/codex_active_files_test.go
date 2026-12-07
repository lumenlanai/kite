package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"reflect"
	"testing"
)

func TestWritableLSOFRetainsWriterIdentity(t *testing.T) {
	// Mac Codex 0.166.0 kept fd 62 writable when /resume opened fd 71 in the
	// same native process. Read-only and non-file descriptors do not prove it.
	got := parseWritableLSOF("p98783\nf62\nau\nn/owned/old.jsonl\nf71\nau\nn/owned/resumed.jsonl\nf72\nar\nn/read-only.jsonl\np98784\nf2\nn/no-access.jsonl\nf3\naw\nn/child.jsonl\n")
	want := []nativeWritableFile{{Handle: "98783:62", Path: "/owned/old.jsonl"}, {Handle: "98783:71", Path: "/owned/resumed.jsonl"}, {Handle: "98784:3", Path: "/child.jsonl"}}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("writer identities: got=%+v want=%+v", got, want)
	}
}

func TestCodexNewWriterIsUniqueAndAmbiguitySticks(t *testing.T) {
	dir := t.TempDir()
	file := func(id, handle string) nativeWritableFile {
		path := filepath.Join(dir, "rollout-2026-11-05T00-00-00-"+id+".jsonl")
		raw, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": map[string]any{"id": id, "cwd": dir, "thread_source": "cli"}})
		if err := os.WriteFile(path, append(raw, '\n'), 0o600); err != nil {
			t.Fatal(err)
		}
		return nativeWritableFile{Handle: handle, Path: path}
	}
	old := file("11111111-1111-4111-8111-111111111111", "pid:62")
	for _, extra := range []map[string]any{{"thread_source": "guardian_review"}, {"source": map[string]any{"subagent": map[string]any{"other": "guardian"}}}} {
		id := "55555555-5555-4555-8555-555555555555"
		path := filepath.Join(dir, "rollout-2026-11-05T00-00-00-"+id+".jsonl")
		payload := map[string]any{"id": id, "cwd": dir}
		for k, v := range extra {
			payload[k] = v
		}
		raw, _ := json.Marshal(map[string]any{"type": "session_meta", "payload": payload})
		if err := os.WriteFile(path, append(raw, '\n'), 0600); err != nil {
			t.Fatal(err)
		}
		got, _, err := codexActiveWriter([]nativeWritableFile{old, {Handle: "guardian", Path: path}}, dir, "", nil, false)
		if err != nil || got != old.Path {
			t.Fatalf("guardian included: %s %v", got, err)
		}
	}
	next := file("22222222-2222-4222-8222-222222222222", "pid:71")
	path, handles, err := codexActiveWriter([]nativeWritableFile{old}, dir, "", nil, false)
	if err != nil || path != old.Path {
		t.Fatalf("first unique writer: %s %v", path, err)
	}
	path, handles, err = codexActiveWriter([]nativeWritableFile{old, next}, dir, old.Path, handles, false)
	if err != nil || path != next.Path {
		t.Fatalf("new writer did not supersede retained old writer: %s %v", path, err)
	}
	if path, _, err := codexActiveWriter([]nativeWritableFile{old, next}, dir, next.Path, handles, false); err != nil || path != next.Path {
		t.Fatalf("stable handles changed active conversation: %s %v", path, err)
	}
	if _, _, err := codexActiveWriter([]nativeWritableFile{old, next}, dir, "", nil, false); !errors.Is(err, errCodexRolloutAmbiguous) {
		t.Fatalf("initial multiple writers were guessed: %v", err)
	}
	a := file("33333333-3333-4333-8333-333333333333", "pid:80")
	b := file("44444444-4444-4444-8444-444444444444", "pid:81")
	all := []nativeWritableFile{old, next, a, b}
	_, observed, err := codexActiveWriter(all, dir, next.Path, handles, false)
	if !errors.Is(err, errCodexRolloutAmbiguous) {
		t.Fatalf("simultaneous new writers were guessed: %v", err)
	}
	if _, _, err := codexActiveWriter(all, dir, next.Path, observed, true); !errors.Is(err, errCodexRolloutAmbiguous) {
		t.Fatalf("unchanged ambiguous handles silently reattached: %v", err)
	}
}
