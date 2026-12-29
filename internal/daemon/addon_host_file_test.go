package daemon

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestStageDaemonAddonFile(t *testing.T) {
	root := t.TempDir()
	data := []byte("local plugin input")
	if err := os.WriteFile(filepath.Join(root, "a.xyz"), data, 0o600); err != nil {
		t.Fatal(err)
	}
	l := &RelayLink{log: zap.NewNop(), http: http.DefaultClient}
	h := &daemonAddonHost{dir: t.TempDir()}
	policy := &wire.WorkspacePolicy{AllowedRoots: []string{root}}
	invoke := wire.AddonInvoke{ReqID: "r", Meta: json.RawMessage(`{"k":"v"}`), File: &wire.AddonFile{
		Root: root, RelPath: "a.xyz", Name: "a.xyz", MaxBytes: 1024, WorkspacePolicy: policy,
	}}
	meta, size, cleanup, err := l.stageDaemonAddonFile(t.Context(), h, invoke, invoke.Meta)
	if err != nil || size != int64(len(data)) {
		t.Fatalf("stage local: %v size=%d", err, size)
	}
	var fields map[string]json.RawMessage
	if json.Unmarshal(meta, &fields) != nil || fields["k"] == nil {
		t.Fatalf("meta did not keep existing keys: %s", meta)
	}
	var fileMeta struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if json.Unmarshal(fields[wire.AddonFileMetaKey], &fileMeta) != nil || fileMeta.Name != "a.xyz" || fileMeta.Size != int64(len(data)) {
		t.Fatalf("file meta: %s", meta)
	}
	get, err := os.ReadFile(fileMeta.Path)
	if err != nil || string(get) != string(data) {
		t.Fatalf("staged bytes: %v %q", err, get)
	}
	if info, err := os.Stat(fileMeta.Path); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("staged mode: %v %v", info, err)
	}
	cleanup()
	if _, err := os.Stat(fileMeta.Path); !os.IsNotExist(err) {
		t.Fatalf("cleanup left staged file: %v", err)
	}
	// RelPath escaping the workspace is rejected, as is an over-limit file.
	escape := invoke
	escape.File = &wire.AddonFile{Root: root, RelPath: "../outside.txt", Name: "x", MaxBytes: 1024, WorkspacePolicy: policy}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, escape, escape.Meta); err == nil {
		t.Fatal("workspace escape was accepted")
	}
	small := invoke
	small.File = &wire.AddonFile{Root: root, RelPath: "a.xyz", Name: "a.xyz", MaxBytes: 1, WorkspacePolicy: policy}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, small, small.Meta); err == nil {
		t.Fatal("oversize input was accepted")
	}
	// Download verifies SHA-256 and forbids redirects.
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/redirect" {
			http.Redirect(w, r, "/file", http.StatusFound)
			return
		}
		_, _ = w.Write(data)
	}))
	defer server.Close()
	l.httpBase = server.URL
	download := invoke
	download.File = &wire.AddonFile{GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: digest}
	meta, size, cleanup, err = l.stageDaemonAddonFile(t.Context(), h, download, download.Meta)
	if err != nil || size != int64(len(data)) {
		t.Fatalf("download: %v size=%d", err, size)
	}
	if json.Unmarshal(meta, &fields) != nil || json.Unmarshal(fields[wire.AddonFileMetaKey], &fileMeta) != nil {
		t.Fatalf("download meta: %s", meta)
	}
	cleanup()
	if _, err := os.Stat(fileMeta.Path); !os.IsNotExist(err) {
		t.Fatal("download cleanup left file")
	}
	bad := download
	bad.File = &wire.AddonFile{GetURL: server.URL + "/redirect", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: digest}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, bad, bad.Meta); err == nil {
		t.Fatal("redirected download was accepted")
	}
	wrong := download
	wrong.File = &wire.AddonFile{GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: "0000000000000000000000000000000000000000000000000000000000000000"}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, wrong, wrong.Meta); err == nil {
		t.Fatal("download digest mismatch accepted")
	}
	noDigest := download
	noDigest.File = &wire.AddonFile{GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, noDigest, noDigest.Meta); err == nil {
		t.Fatal("download without SHA-256 accepted")
	}
	wrongSize := download
	wrongSize.File = &wire.AddonFile{GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data) + 1), MaxBytes: 1024, SHA256: digest}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, wrongSize, wrongSize.Meta); err == nil {
		t.Fatal("download with wrong size accepted")
	}
	// An external plain-http URL is refused even when loopback/private dialing
	// would otherwise be allowed by test transports.
	l.httpBase = "https://kite.example"
	external := download
	external.File = &wire.AddonFile{GetURL: server.URL + "/file", Name: "a.xyz", Size: int64(len(data)), MaxBytes: 1024, SHA256: digest}
	if _, _, _, err := l.stageDaemonAddonFile(t.Context(), h, external, external.Meta); err == nil {
		t.Fatal("external http download accepted")
	}
}
