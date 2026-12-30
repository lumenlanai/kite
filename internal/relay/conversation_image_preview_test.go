package relay

import (
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestConversationImagePreviewChecksSessionAccess(t *testing.T) {
	broken := NewApp(&Config{SessionArchiveLocalDir: "/dev/null/archive"}, zap.NewNop())
	for code, app := range map[string]*App{"file_storage_not_configured": newTestApp(), "file_transfer_unavailable": broken} {
		if got := fileStorageFailures(t, app); got != [3]string{code, code, code} {
			t.Fatalf("storage failure codes = %q, want %q", got, code)
		}
	}
	a := newTestApp()
	dc := seedOwnedMachine(a, "owner", "m-image", "")
	seedTUISession(t, a, "m-image", "s-image", "codex")
	s, _ := a.sessions.Get("s-image")
	a.archiveStore = &conversationFileStore{&localArchiveStore{base: t.TempDir()}}
	req := wire.FileReadRequest{ReqID: "image", MachineID: s.MachineID, Root: s.Workspace, SessionID: s.ID, RelPath: "/outside/shot.png"}
	for _, actor := range []string{"other", "owner"} {
		a.onFileReadRequest(actor, req)
		frames := collectDaemonFrames(dc)
		if actor == "other" {
			if len(frames) != 0 {
				t.Fatal("unreadable conversation reached daemon")
			}
			continue
		}
		if len(frames) != 1 || frames[0].Type != wire.TypeFileReadRequest {
			t.Fatalf("image request not routed: %+v", frames)
		}
		var got wire.FileReadRequest
		if frames[0].Decode(&got) != nil || got.SessionID != s.ID || got.WorkspacePolicy == nil || got.RelPath != req.RelPath || got.MaxBytes != wire.MaxMediaPreviewBytes {
			t.Fatalf("authorized image request lost its guard: %+v", got)
		}
	}
	req.SessionID = "missing"
	a.onFileReadRequest("owner", req)
	if len(collectDaemonFrames(dc)) != 0 {
		t.Fatal("unknown conversation reached daemon")
	}
}

// 没配文件存储（重试没用）与配了却没打开（可以重试）回不同的码；预览、下载、上传三处一致。
func fileStorageFailures(t *testing.T, a *App) [3]string {
	t.Helper()
	dc := seedOwnedMachine(a, "owner", "m-image", "")
	var got [3]string
	for i := range got {
		id := string(rune('a' + i))
		a.fileReqs.recordAgent(id, "owner", "m-image", "/w", func(f wire.Frame) {
			var resp struct{ Error string }
			if err := f.Decode(&resp); err != nil {
				t.Error(err)
			}
			got[i] = resp.Error
		})
	}
	a.onFileReadRequest("owner", wire.FileReadRequest{ReqID: "a", MachineID: "m-image", Root: "/w", RelPath: "a.md"})
	a.onFileGetRequest("owner", wire.FileGetRequest{ReqID: "b", MachineID: "m-image", Root: "/w", RelPath: "a.md"})
	a.onFilePutInit("owner", wire.FilePutInit{ReqID: "c", MachineID: "m-image", Root: "/w", RelPath: "a.md", Size: 1})
	if len(collectDaemonFrames(dc)) != 0 {
		t.Fatal("request without storage reached daemon")
	}
	return got
}

func TestFileStatSessionRootNeedsOwnSession(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "owner", "m-stat", "")
	seedOwnedMachine(a, "owner", "m-other", "")
	seedTUISession(t, a, "m-stat", "s-stat", "antigravity")
	seedTUISession(t, a, "m-other", "s-other", "antigravity")
	s, _ := a.sessions.Get("s-stat")
	for _, tc := range []struct {
		name, actor, sessionID, root, wantID string
	}{
		{"owner", "owner", s.ID, s.Workspace, s.ID},
		{"other-machine", "owner", "s-other", s.Workspace, ""},
		{"other-root", "owner", s.ID, "/other", ""},
		{"missing", "owner", "s-missing", s.Workspace, ""},
		{"other-actor", "other", s.ID, s.Workspace, ""},
		{"ended", "owner", s.ID, s.Workspace, s.ID},
		{"archived", "owner", s.ID, s.Workspace, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if tc.name == "ended" {
				a.sessions.Done(s.ID, "closed")
			}
			if tc.name == "archived" {
				if changed, err := a.sessions.ArchiveEndedDurable(s.ID); err != nil || !changed {
					t.Fatalf("archive session: changed=%t, err=%v", changed, err)
				}
			}
			a.onFileStatRequest(tc.actor, wire.FileStatRequest{
				ReqID: tc.name, MachineID: s.MachineID, SessionID: tc.sessionID, Root: tc.root, Paths: []string{"/outside/plan.md"},
			})
			frames := collectDaemonFrames(dc)
			if tc.actor != "owner" {
				if len(frames) != 0 {
					t.Fatal("unauthorized file.stat reached the daemon")
				}
				return
			}
			var got wire.FileStatRequest
			if len(frames) != 1 || frames[0].Type != wire.TypeFileStatRequest || frames[0].Decode(&got) != nil || got.SessionID != tc.wantID {
				t.Fatalf("file.stat frame = %+v, session ID = %q, want %q", frames, got.SessionID, tc.wantID)
			}
		})
	}
}

func TestFileReadRawMaxBytesForwarding(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "owner", "m-raw", "")
	a.archiveStore = &conversationFileStore{&localArchiveStore{base: t.TempDir()}}
	a.onFileReadRequest("owner", wire.FileReadRequest{ReqID: "raw", MachineID: "m-raw", Root: "/w", RelPath: "a.bin", RawMaxBytes: 1234})
	frames := collectDaemonFrames(dc)
	if len(frames) != 1 || frames[0].Type != wire.TypeFileReadRequest {
		t.Fatalf("raw request not routed: %+v", frames)
	}
	var got wire.FileReadRequest
	if frames[0].Decode(&got) != nil || got.RawMaxBytes != 1234 || got.MaxBytes != 1234 {
		t.Fatalf("raw request fields: %+v", got)
	}
	a.onFileReadRequest("owner", wire.FileReadRequest{ReqID: "raw2", MachineID: "m-raw", Root: "/w", RelPath: "a.bin", RawMaxBytes: 60 << 20})
	frames = collectDaemonFrames(dc)
	if len(frames) != 1 || frames[0].Decode(&got) != nil || got.RawMaxBytes != wire.MaxAttachmentBytes || got.MaxBytes != wire.MaxAttachmentBytes {
		t.Fatalf("raw hard limit clamp: %+v", got)
	}
}
