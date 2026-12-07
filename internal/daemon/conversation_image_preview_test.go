package daemon

import (
	"bytes"
	"context"
	"fmt"
	"image"
	"image/png"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

func TestConversationImagePreviewRequiresLocalReference(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.conf"))
	root := filepath.Join(dir, "workspace")
	must(os.MkdirAll(root, 0700))
	var pngBytes bytes.Buffer
	must(png.Encode(&pngBytes, image.NewRGBA(image.Rect(0, 0, 1, 1))))
	write := func(name string, data []byte) string {
		t.Helper()
		path := filepath.Join(dir, name)
		must(os.MkdirAll(filepath.Dir(path), 0700))
		must(os.WriteFile(path, data, 0600))
		return path
	}
	path := write(".codex/shot.png", pngBytes.Bytes())
	unseen := write("unseen.png", pngBytes.Bytes())
	nonImage := write("fake.png", []byte("plain text"))
	credential := write(".ssh/credential.png", pngBytes.Bytes())
	linkPath := filepath.Join(dir, "link.png")
	haveLink := os.Symlink(path, linkPath) == nil
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	sup := NewProcSupervisor(ctx, &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	s := &ptySession{sup: sup, sessionID: "s-preview", workspace: root}
	s.configureConv("codex")
	sup.sessions[s.sessionID] = s
	record := func(path, id string) {
		line := fmt.Sprintf(`{"timestamp":"2026-11-13T08:00:00Z","type":"event_msg","payload":{"type":"item_completed","item":{"type":"ImageView","id":%q,"path":%q}}}`, id, path)
		s.convProj.FeedBatchNoDefer([]convproj.Line{{Data: []byte(line)}}, time.Now().UnixMilli())
	}
	// Catch-up is muted even when nobody watches; it must still establish provenance.
	s.convCatchUp(true)
	record(path, "outside")
	s.convCatchUp(false)
	record(nonImage, "fake")
	record(credential, "credential")
	if haveLink {
		record(linkPath, "link")
	}
	var uploaded []byte
	puts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		puts++
		uploaded, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	l := &RelayLink{sup: sup, log: zap.NewNop(), http: server.Client()}
	req := wire.FileReadRequest{SessionID: s.sessionID, Root: root, RelPath: path, Mode: wire.FileModePresigned, Ref: "slot", PutURL: server.URL, WorkspacePolicy: &wire.WorkspacePolicy{AllowedRoots: []string{dir}}}
	if got := l.handleFileRead(req); got.Status != "ok" || got.Kind != "image" || puts != 1 || !bytes.Equal(uploaded, pngBytes.Bytes()) {
		t.Fatalf("recorded image outside cwd: %+v puts=%d", got, puts)
	}
	deny := func(why string, req wire.FileReadRequest) {
		t.Helper()
		puts = 0
		if got := l.handleFileRead(req); got.Status == "ok" || puts != 0 {
			t.Fatalf("%s was allowed: %+v puts=%d", why, got, puts)
		}
	}
	for _, p := range []string{unseen, nonImage, credential, filepath.Join(dir, "nested") + string(os.PathSeparator) + ".." + string(os.PathSeparator) + ".codex/shot.png"} {
		bad := req
		bad.RelPath = p
		deny(p, bad)
	}
	bad := req
	bad.SessionID = "other"
	deny("other conversation", bad)
	bad = req
	bad.SessionID = ""
	deny("general file browsing", bad)
	bad = req
	bad.WorkspacePolicy = nil
	deny("missing policy", bad)
	bad = req
	bad.WorkspacePolicy = &wire.WorkspacePolicy{AllowedRoots: []string{root}}
	deny("outside machine policy", bad)
	bad = req
	bad.MaxBytes = 1
	deny("size limit", bad)
	if haveLink {
		must(os.Remove(linkPath))
		must(os.Symlink(unseen, linkPath))
		bad = req
		bad.RelPath = linkPath
		deny("retargeted symlink", bad)
		// A fresh local projection rereading the native record must retain the old pin.
		s.convImages = convImageReferences{}
		record(linkPath, "link-after-restart")
		deny("retargeted symlink after replay", bad)
	}
}
