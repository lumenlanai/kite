package daemon

import (
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/daemon/daemontest/assertions"
	"github.com/lumenlanai/kite/wire"
)

// want 是断言：失败落在调用行（t.Helper），不为每条断言铺三行。
var want = assertions.Want

func TestHandleFileRead(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	var uploaded []byte
	puts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		puts++
		uploaded, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	link := &RelayLink{log: zap.NewNop(), http: server.Client()}
	read := func(name string, max, raw int64) wire.FileReadResponse {
		t.Helper()
		puts, uploaded = 0, nil
		return link.handleFileRead(wire.FileReadRequest{ReqID: "read", Root: root, RelPath: name, Mode: wire.FileModePresigned, Ref: "slot", PutURL: server.URL, MaxBytes: max, RawMaxBytes: raw})
	}
	must(os.WriteFile(filepath.Join(root, "plain.txt"), []byte("文本原文\n"), 0600))
	if got := read("plain.txt", 0, 0); got.Status != "ok" || got.Binary || string(uploaded) != "文本原文\n" || puts != 1 {
		t.Fatalf("plain: %+v puts=%d", got, puts)
	}
	must(os.WriteFile(filepath.Join(root, "blob.bin"), []byte("a\x00b"), 0600))
	if got := read("blob.bin", 0, 0); got.Status != "ok" || !got.Binary || puts != 0 {
		t.Fatalf("binary without raw: %+v puts=%d", got, puts)
	}
	if got := read("missing.txt", 0, 0); got.Error != wire.FileReadErrorNotFound || puts != 0 {
		t.Fatalf("missing: %+v puts=%d", got, puts)
	}
	if got := read("../private.txt", 0, 0); got.Error != wire.FileReadErrorFailed || puts != 0 {
		t.Fatalf("sandbox: %+v puts=%d", got, puts)
	}
	must(os.WriteFile(filepath.Join(root, "picture.png"), []byte("image"), 0600))
	if got := read("picture.png", 0, 0); got.Status != "ok" || got.Kind != wire.FilePreviewKindImage || string(uploaded) != "image" || puts != 1 {
		t.Fatalf("image: %+v puts=%d", got, puts)
	}
}

func TestHandleFileReadRawMaxBytes(t *testing.T) {
	must := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	root := t.TempDir()
	var uploaded []byte
	puts := 0
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		puts++
		uploaded, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusOK)
	}))
	defer server.Close()
	link := &RelayLink{log: zap.NewNop(), http: server.Client()}
	raw := []byte("PK\x03\x04\x00raw-bytes")
	must(os.WriteFile(filepath.Join(root, "report.bin"), raw, 0600))
	read := func(max, rawMax int64) wire.FileReadResponse {
		t.Helper()
		puts, uploaded = 0, nil
		return link.handleFileRead(wire.FileReadRequest{ReqID: "read", Root: root, RelPath: "report.bin", Mode: wire.FileModePresigned, Ref: "slot", PutURL: server.URL, MaxBytes: max, RawMaxBytes: rawMax})
	}
	got := read(0, int64(len(raw)))
	if got.Status != "ok" || got.Binary || got.Kind != "" || puts != 1 || !bytes.Equal(uploaded, raw) || got.Size != int64(len(raw)) || got.Digest == "" {
		t.Fatalf("raw staging: %+v puts=%d bytes=%d", got, puts, len(uploaded))
	}
	if got := read(0, 0); got.Status != "ok" || !got.Binary || puts != 0 {
		t.Fatalf("legacy binary shortcut: %+v puts=%d", got, puts)
	}
	if got := read(0, int64(len(raw)-1)); got.Status == "ok" || got.Error != "file_transfer_too_large" || puts != 0 {
		t.Fatalf("raw over limit: %+v puts=%d", got, puts)
	}
	if got := read(int64(len(raw)-1), int64(len(raw))); got.Status == "ok" || got.Error != "file_transfer_too_large" || puts != 0 {
		t.Fatalf("maxBytes cap: %+v puts=%d", got, puts)
	}
}
