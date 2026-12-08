package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/convproj"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type conversationFileStore struct{ *localArchiveStore }

func (*conversationFileStore) Backend() string { return "oss" }
func (*conversationFileStore) SignPut(context.Context, string, string, bool) (string, error) {
	return "https://upload.invalid/slot", nil
}
func (*conversationFileStore) URL(context.Context, string) (string, error) {
	return "https://download.invalid/slot", nil
}

// Record the file policy arguments so the core routing test can check the generated object key.
type fileTransferPolicyFixture struct {
	frameTestPlugin
	singleUserPolicy
	method, key, contentType string
	audience                 ext.TeamFileAudience
}

func (*fileTransferPolicyFixture) TeamFileXferAvailable() bool { return true }
func (p *fileTransferPolicyFixture) TeamFileXferURL(method, key, contentType string, audience ext.TeamFileAudience) (string, error) {
	p.method, p.key, p.contentType, p.audience = method, key, contentType, audience
	return "https://transfer.invalid/slot", nil
}

func TestReadConversationFile(t *testing.T) {
	t.Run("relay file transfer policy", func(t *testing.T) {
		a := newTestApp()
		policy := &fileTransferPolicyFixture{}
		a.plugins = []ext.RelayPlugin{policy}
		a.caps.TeamPolicy = true
		a.archiveStore = &localArchiveStore{base: t.TempDir()}
		const mimeType = "text/plain"
		mode, ref, put := a.mintFileReadXferSlot("owner", mimeType, "", false, ext.TeamFileBrowser)
		key := fileXferKey(archiveUserID("owner"), ref)
		if mode != wire.FileModePresigned || ref == "" || put != "https://transfer.invalid/slot" ||
			policy.method != http.MethodPut || policy.key != key || policy.contentType != mimeType || policy.audience != ext.TeamFileBrowser {
			t.Fatalf("core routed upload to %q %q as %q, ref=%q", policy.method, policy.key, mode, ref)
		}
		for _, audience := range []ext.TeamFileAudience{ext.TeamFileBrowser, ext.TeamFileWorkspace} {
			if get, err := a.fileXferGetURL(t.Context(), key, audience); err != nil || get != put || policy.method != http.MethodGet ||
				policy.key != key || policy.contentType != "" || policy.audience != audience {
				t.Fatalf("core routed download to %q %q for %q: %v", policy.method, policy.key, policy.audience, err)
			}
		}
	})
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a := newTestApp()
	dc := seedOwnedMachine(a, "file-owner", "m-file", "")
	store := &conversationFileStore{&localArchiveStore{base: t.TempDir()}}
	a.archiveStore = store
	repo := newMemArchiveRepo()
	a.archiveRepo = repo
	p := convproj.New(convproj.Options{SessionID: "s-file", Vendor: convproj.VendorDSH})
	p.DSHUser("first", "attachment", 1000, "", "kite", nil, nil)
	rec := p.Record(convproj.RecordOptions{MachineID: "m-file", EndedAt: 2000, Complete: true})
	rec.Workspace = "/w"
	rec.Items[0].Attachments = []wire.ConvAttachment{{Kind: "file", Path: "/w/.kite-uploads/report.docx"}, {Kind: "file", Path: "/outside/private.txt"}, {Kind: "file", Path: "/w/clip.mp4"}, {Kind: "file", Path: "/w/rec.mkv"}, {Kind: "file", Path: "/w/big.mp4"}}
	row := SessionArchive{ID: "arch_file", SessionID: "s-file", AccountID: "file-owner", MachineID: "m-file", Workspace: "/w", Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	digest, err := a.putSessionRecord(ctx, row, rec)
	must(err)
	must(repo.Save(ctx, row))
	must(repo.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative, Version: 1, Items: len(rec.Items), Digest: digest, At: time.Now().UTC()}))
	credential := agentCredential{ID: "file-reader", Owner: "file-owner", Scopes: agentScopes}
	call := func(c agentCredential, path string, offset int64) (map[string]any, error) {
		t.Helper()
		args, _ := json.Marshal(map[string]any{"sessionId": "s-file", "path": path, "offset": offset})
		v, e := a.agentToolCall(ctx, c, "kite_read_conversation_file", args)
		raw, _ := json.Marshal(v)
		var out map[string]any
		_ = json.Unmarshal(raw, &out)
		return out, e
	}
	file := "/w/.kite-uploads/report.docx"
	for _, tc := range []struct {
		path, code string
		c          agentCredential
	}{
		{"/w/not-mentioned.txt", "path_not_in_conversation", credential},
		{file, "not_found", agentCredential{ID: "other", Owner: "another-owner", Scopes: agentScopes}},
		{file, "scope_denied", agentCredential{ID: "limited", Owner: "file-owner", Scopes: []string{"remote.exec"}}},
		{file, "scope_denied", agentCredential{ID: "limited-machine", Owner: "file-owner", Scopes: agentScopes, Machines: []string{"m-other"}}},
	} {
		if _, err := call(tc.c, tc.path, 0); err == nil || err.Error() != tc.code {
			t.Fatalf("%s: %v", tc.code, err)
		}
		if frames := collectDaemonFrames(dc); len(frames) != 0 {
			t.Fatalf("rejected read sent %d frames", len(frames))
		}
	}
	for _, tc := range []struct{ path, reason string }{{"/outside/private.txt", "outside_workspace"}, {file, "machine_update_required"}} {
		got, err := call(credential, tc.path, 0)
		if err != nil || got["reason"] != tc.reason || got["contentType"] != "none" || len(collectDaemonFrames(dc)) != 0 {
			t.Fatalf("denial: %v %v", got, err)
		}
	}
	dc.fileReadExtractCap = true
	text := strings.Repeat("a", 65535) + "文末"
	for _, offset := range []int64{0, 65535} {
		type result struct {
			got map[string]any
			err error
		}
		done := make(chan result, 1)
		go func() { v, e := call(credential, file, offset); done <- result{v, e} }()
		select {
		case msg := <-dc.send:
			var req wire.FileReadRequest
			if msg.json.Type != wire.TypeFileReadRequest || msg.json.Decode(&req) != nil || !req.Extract || !req.OfficeKinds || req.MaxBytes != wire.MaxAttachmentBytes || req.RelPath != ".kite-uploads/report.docx" || req.Root != "/w" || req.PutContentType != "text/plain; charset=utf-8" {
				t.Fatalf("read request: %+v", req)
			}
			must(store.Put(ctx, fileXferKey(archiveUserID("file-owner"), req.Ref), []byte(text), req.PutContentType))
			digest := sha256.Sum256([]byte(text))
			a.onFileReadResponse("m-file", wire.FileReadResponse{ReqID: req.ReqID, Status: "ok", Mode: wire.FileModePresigned, Ref: req.Ref, Name: "report.docx", Size: 1000000, Kind: "docx", Extracted: true, TextSize: int64(len(text)), Digest: hex.EncodeToString(digest[:])})
		case <-ctx.Done():
			t.Fatal("no file.read request")
		}
		select {
		case r := <-done:
			want := text[:65535]
			if offset > 0 {
				want = "文末"
			}
			if r.err != nil || r.got["contentType"] != "extracted_text" || r.got["content"] != want || r.got["size"] != float64(1000000) || r.got["truncated"] != (offset == 0) {
				t.Fatalf("page metadata/error: size=%v type=%v len=%d err=%v", r.got["size"], r.got["contentType"], len(want), r.err)
			}
			if _, has := r.got["pagePlayback"]; has {
				t.Fatal("非视频不带 pagePlayback")
			}
			if offset == 0 && r.got["nextOffset"] != float64(65535) {
				t.Fatalf("UTF-8 cursor: %v", r.got["nextOffset"])
			}
		case <-ctx.Done():
			t.Fatal("file read did not return")
		}
		if len(collectDaemonFrames(dc)) != 0 {
			t.Fatal("read sent more than one file frame")
		}
	}
	// c_7529db661d25：视频另带 pagePlayback，只按扩展名与大小判断。
	for _, tc := range []struct {
		path, want string
		size       int64
	}{{"/w/clip.mp4", "playable", 743 << 10}, {"/w/rec.mkv", "unsupported_format", 1 << 20}, {"/w/big.mp4", "too_large", 600 << 20}} {
		done := make(chan map[string]any, 1)
		go func() { v, _ := call(credential, tc.path, 0); done <- v }()
		select {
		case msg := <-dc.send:
			var req wire.FileReadRequest
			if msg.json.Decode(&req) != nil {
				t.Fatal("decode request")
			}
			a.onFileReadResponse("m-file", wire.FileReadResponse{ReqID: req.ReqID, Status: "ok", Name: strings.TrimPrefix(tc.path, "/w/"), Size: tc.size, Kind: "video", Binary: true})
		case <-ctx.Done():
			t.Fatal("no file.read request")
		}
		if got := <-done; got["pagePlayback"] != tc.want || got["reason"] != "unsupported_format" || got["format"] != "video" {
			t.Fatalf("%s: %v", tc.path, got)
		}
	}
	a.hub.removeDaemon("m-file", dc)
	if got, err := call(credential, file, 0); err != nil || got["reason"] != "machine_offline" || len(collectDaemonFrames(dc)) != 0 {
		t.Fatalf("offline: %v %v", got, err)
	}
	found := false
	for _, tool := range a.agentMCPTools(credential) {
		if tool.Name == "kite_read_conversation_file" {
			found = tool.Annotations != nil && tool.Annotations.ReadOnlyHint && sessiontools.IsRead(tool.Name)
		}
	}
	if !found {
		t.Fatal("read_conversation_file is not discoverable as read-only")
	}
}
