package daemon

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestStageDaemonAddonFile(t *testing.T) {
	root := t.TempDir()
	data := []byte("local plugin input")
	large := bytes.Repeat([]byte("0123456789abcdef"), 1<<16+1)
	for name, body := range map[string][]byte{"a.xyz": data, "big.bin": large} {
		if err := os.WriteFile(filepath.Join(root, name), body, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	l := &RelayLink{log: zap.NewNop(), http: http.DefaultClient, cfg: &Config{Token: "machine-token"}}
	h := &daemonAddonHost{dir: t.TempDir()}
	policy := &wire.WorkspacePolicy{AllowedRoots: []string{root}}
	invoke := wire.AddonInvoke{ReqID: "call-r", InstallID: "ad_1", Meta: json.RawMessage(`{"k":"v"}`), File: &wire.AddonFile{Root: root, RelPath: "a.xyz", Name: "a.xyz", MaxBytes: 1024, WorkspacePolicy: policy}}
	meta, size, cleanup, err := l.stageDaemonAddonFile(t.Context(), h, invoke, invoke.Meta)
	var fields map[string]json.RawMessage
	var fileMeta struct {
		Path, Name string
		Size       int64
	}
	if err != nil || size != int64(len(data)) || json.Unmarshal(meta, &fields) != nil || json.Unmarshal(fields[wire.AddonFileMetaKey], &fileMeta) != nil || fileMeta.Name != "a.xyz" {
		t.Fatalf("stage local: %v %s", err, meta)
	}
	cleanup()
	if _, err := os.Stat(fileMeta.Path); !os.IsNotExist(err) {
		t.Fatal("cleanup left staged file")
	}
	if entries, _ := os.ReadDir(filepath.Join(h.dir, "tmp")); len(entries) != 0 {
		t.Fatalf("daemon tmp not empty: %d", len(entries))
	}
	escape := invoke
	escape.File = &wire.AddonFile{Root: root, RelPath: "../outside.txt", Name: "x", MaxBytes: 1024, WorkspacePolicy: policy}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, escape, escape.Meta); err == nil {
		t.Fatal("workspace escape accepted")
	}
	if err := os.Symlink(filepath.Join(t.TempDir(), "secret"), filepath.Join(root, "link-out")); err == nil {
		link := invoke
		link.File = &wire.AddonFile{Root: root, RelPath: "link-out", Name: "x", MaxBytes: 1024, WorkspacePolicy: policy}
		if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, link, link.Meta); err == nil {
			t.Fatal("out-of-root symlink accepted")
		}
	}
	bigSum := sha256.Sum256(large)
	bigDigest := hex.EncodeToString(bigSum[:])
	bigInvoke := invoke
	bigInvoke.File = &wire.AddonFile{Root: root, RelPath: "big.bin", Name: "big.bin", MaxBytes: 2 << 20, WorkspacePolicy: policy, SHA256: bigDigest}
	if _, size, cleanup, err = l.stageDaemonAddonFile(t.Context(), h, bigInvoke, bigInvoke.Meta); err != nil || size != int64(len(large)) {
		t.Fatalf("stage >1MiB: %v %d", err, size)
	}
	cleanup()
	wrongBig := bigInvoke
	wrongBig.File = &wire.AddonFile{Root: root, RelPath: "big.bin", Name: "big.bin", MaxBytes: 2 << 20, WorkspacePolicy: policy, SHA256: strings.Repeat("0", 64)}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, wrongBig, wrongBig.Meta); err == nil {
		t.Fatal("wrong >1MiB digest accepted")
	}
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	var gotAuth, gotInstall, gotCall string
	used := map[string]bool{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/file", http.StatusFound)
			return
		}
		if strings.HasPrefix(r.URL.Path, "/v1/addon-files/") {
			if r.Header.Get("Authorization") != "Bearer machine-token" {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			if used[r.URL.Path] {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			used[r.URL.Path] = true
			gotAuth, gotInstall, gotCall = r.Header.Get("Authorization"), r.Header.Get("X-Kite-Install-Id"), r.Header.Get("X-Kite-Call-Id")
		} else {
			gotAuth = r.Header.Get("Authorization")
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	l.httpBase = server.URL
	download := invoke
	download.File = &wire.AddonFile{GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: digest}
	if _, size, cleanup, err = l.stageDaemonAddonFile(t.Context(), h, download, download.Meta); err != nil || size != int64(len(data)) || gotAuth != "" {
		t.Fatalf("same-origin non-handoff: %v auth=%q", err, gotAuth)
	} else {
		cleanup()
	}
	handoff := download
	handoff.File = &wire.AddonFile{GetURL: "/v1/addon-files/tok1", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: digest}
	if _, size, cleanup, err = l.stageDaemonAddonFile(t.Context(), h, handoff, handoff.Meta); err != nil || size != int64(len(data)) || gotAuth != "Bearer machine-token" || gotInstall != "ad_1" || gotCall != "call-r" {
		t.Fatalf("handoff auth: %v auth=%q install=%q call=%q", err, gotAuth, gotInstall, gotCall)
	} else {
		cleanup()
	}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, handoff, handoff.Meta); err == nil {
		t.Fatal("handoff replay accepted")
	}
	handoff.File.GetURL = "/v1/addon-files/tok2"
	l.cfg.Token = "wrong-token"
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, handoff, handoff.Meta); err == nil {
		t.Fatal("wrong machine token accepted")
	}
	l.cfg.Token = "machine-token"
	if _, _, cleanup, err := l.stageDaemonAddonFile(t.Context(), h, handoff, handoff.Meta); err != nil {
		t.Fatalf("wrong token consumed ticket: %v", err)
	} else {
		cleanup()
	}
	for name, file := range map[string]*wire.AddonFile{
		"redirect":  {GetURL: server.URL + "/redirect", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: digest},
		"wronghash": {GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: strings.Repeat("0", 64)},
		"nohash":    {GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024},
		"wrongsize": {GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data) + 1), MaxBytes: 1024, SHA256: digest},
	} {
		bad := download
		bad.File = file
		if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, bad, bad.Meta); err == nil {
			t.Fatalf("%s download accepted", name)
		}
	}
	l.httpBase = "https://kite.example"
	external := download
	external.File = &wire.AddonFile{GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: digest}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, external, external.Meta); err == nil {
		t.Fatal("external http download accepted")
	}
}
