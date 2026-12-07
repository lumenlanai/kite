package daemon

import (
	"archive/zip"
	"bytes"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/daemon/daemontest/assertions"
	"github.com/lumenlanai/kite/internal/officetext"
	"github.com/lumenlanai/kite/wire"
)

func TestHandleFileRead(t *testing.T) {
	must := func(err error) {
		t.Helper()
		want(t, err == nil, "%v", err)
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
	read := func(name string, office, extract bool, max int64) wire.FileReadResponse {
		t.Helper()
		puts, uploaded = 0, nil
		return link.handleFileRead(wire.FileReadRequest{ReqID: "read", Root: root, RelPath: name, Mode: wire.FileModePresigned, Ref: "slot", PutURL: server.URL, OfficeKinds: office, Extract: extract, MaxBytes: max})
	}
	for _, name := range []string{"drawing.docx", "Tables.xlsx", "shapes.pptx"} {
		data, err := os.ReadFile(filepath.Join("../officetext/testdata", name))
		must(err)
		must(os.WriteFile(filepath.Join(root, name), data, 0600))
		t.Run(name, func(t *testing.T) {
			got := read(name, true, false, 0)
			kind, mime := wire.PreviewKindOf(name)
			if got.Status != "ok" || got.Kind != kind || got.MimeType != mime || puts != 1 || !bytes.Equal(uploaded, data) {
				t.Fatalf("Office read: %+v puts=%d bytes=%d", got, puts, len(uploaded))
			}
			got = read(name, false, false, 0)
			if got.Status != "ok" || !got.Binary || got.Kind != "" || puts != 0 {
				t.Fatalf("legacy: %+v puts=%d", got, puts)
			}
			got = read(name, true, false, int64(len(data)-1))
			if got.Error != "file_transfer_too_large" || puts != 0 {
				t.Fatalf("oversize: %+v puts=%d", got, puts)
			}
			got = read(name, true, true, 0)
			text := string(uploaded)
			if got.Status != "ok" || !got.Extracted || got.TextSize != int64(len(uploaded)) || got.Size != int64(len(data)) || puts != 1 || text == "" {
				t.Fatalf("extract: %+v puts=%d", got, puts)
			}
			if name == "drawing.docx" && !strings.Contains(text, "МОНИТОРИНГ СМИ") {
				t.Fatalf("docx body: %.200s", text)
			}
			if name == "Tables.xlsx" && (strings.Count(text, "## 工作表：") != 12 || !strings.Contains(text, "\t")) {
				t.Fatalf("xlsx sheets: %.200s", text)
			}
			if name == "shapes.pptx" && (strings.Count(text, "## 第 ") != 6 || strings.Index(text, "## 第 1 页") >= strings.Index(text, "## 第 2 页")) {
				t.Fatalf("slide order: %.200s", text)
			}
		})
	}
	if got := read("missing.txt", false, false, 0); got.Error != "file_not_found" || puts != 0 {
		t.Fatalf("missing: %+v puts=%d", got, puts)
	}
	if got := read("../private.txt", false, false, 0); got.Error != "file_read_failed" || puts != 0 {
		t.Fatalf("sandbox: %+v puts=%d", got, puts)
	}
	must(os.WriteFile(filepath.Join(root, "plain.txt"), []byte("文本原文\n"), 0600))
	if got := read("plain.txt", true, true, 0); got.Status != "ok" || got.Extracted || string(uploaded) != "文本原文\n" || puts != 1 {
		t.Fatalf("plain: %+v puts=%d", got, puts)
	}
	must(os.WriteFile(filepath.Join(root, "image.png"), []byte("image"), 0600))
	if got := read("image.png", true, true, 0); got.Status != "ok" || got.Kind != "image" || puts != 0 {
		t.Fatalf("unsupported: %+v puts=%d", got, puts)
	}
	for _, bomb := range []bool{false, true} {
		var buf bytes.Buffer
		z := zip.NewWriter(&buf)
		w, err := z.Create("word/document.xml")
		must(err)
		if bomb {
			chunk := bytes.Repeat([]byte(" "), 1<<20)
			for range 51 {
				if _, err = w.Write(chunk); err != nil {
					t.Fatal(err)
				}
			}
		} else {
			if _, err = w.Write([]byte("<broken>")); err != nil {
				t.Fatal(err)
			}
		}
		must(z.Close())
		must(os.WriteFile(filepath.Join(root, "invalid.docx"), buf.Bytes(), 0600))
		result, _ := officetext.Extract(bytes.NewReader(buf.Bytes()), int64(buf.Len()), "docx")
		if result.BytesRead > officetext.MaxTotalBytes {
			t.Fatalf("decompression exceeded budget: %d", result.BytesRead)
		}
		if got := read("invalid.docx", true, true, 0); got.Error != "file_read_failed" || puts != 0 {
			t.Fatalf("invalid bomb=%v: %+v puts=%d", bomb, got, puts)
		}
	}
}

// want 是断言：失败落在调用行（t.Helper），不为每条断言铺三行。
var want = assertions.Want
