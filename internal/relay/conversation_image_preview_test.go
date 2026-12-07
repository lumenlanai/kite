package relay

import (
	"testing"

	"github.com/lumenlanai/kite/wire"
)

func TestConversationImagePreviewChecksSessionAccess(t *testing.T) {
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
