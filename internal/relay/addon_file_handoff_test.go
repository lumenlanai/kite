package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

func extractManifest(t *testing.T) (*addon.Manifest, addon.AppFileHandler) {
	t.Helper()
	m, err := addon.Parse([]byte(`{"name":"reader","version":"1.0.0","description":"Reader plugin","extensions":{"com.lumenlan.kite":{
		"protocol":"1.5","toolPrefix":"reader","displayName":{"en":"Reader","zh":"读取器"},"description":{"en":"Reader","zh":"读取器"},"category":"other","hosts":[],
		"app":{"entry":"main","views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主"}},{"name":"doc","file":"com.lumenlan.kite/ui/doc.html","title":{"en":"Doc","zh":"文档"}}],
			"uses":["extract"],"fileHandlers":[{"view":"doc","extensions":[".xyz"],"maxBytes":64,"extractTool":"extract"}]},
		"tools":{"extract":{"server":"s","risk":"read","label":{"en":"Extract","zh":"提取"}}}}}}`), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"s":{"type":"stdio","command":"./bin/server"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return m, m.App.FileHandlers[0]
}

func TestAddonFileRunnerStageEndpoint(t *testing.T) {
	dir := t.TempDir()
	r := newPluginRunner("runner-secret", dir)
	srv := httptest.NewServer(r.routes())
	defer srv.Close()
	client := srv.Client()
	base := srv.URL

	// healthz advertises both fetch and file ability.
	req, _ := http.NewRequest(http.MethodGet, base+"/healthz", nil)
	req.Header.Set("Authorization", "Bearer runner-secret")
	res, err := client.Do(req)
	if err != nil || res.StatusCode != http.StatusNoContent {
		t.Fatalf("healthz: %v %v", res, err)
	}
	if !runnerFetches(res.Header) || !runnerFiles(res.Header) {
		t.Fatalf("healthz caps: %q", res.Header.Get(wire.AddonRunnerCapsHeader))
	}
	res.Body.Close()

	data := []byte("staged file bytes")
	sum := sha256.Sum256(data)
	digest := hex.EncodeToString(sum[:])
	stage := func(body []byte, install, call, hash string) *http.Response {
		t.Helper()
		req, _ := http.NewRequest(http.MethodPost, base+"/v1/stage-file", bytes.NewReader(body))
		req.Header.Set("Authorization", "Bearer runner-secret")
		req.Header.Set("X-Kite-Install-Id", install)
		req.Header.Set("X-Kite-Call-Id", call)
		req.Header.Set("X-Kite-File-Sha256", hash)
		res, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		return res
	}
	res = stage([]byte("x"), "ad_1", "call_1", digest)
	if res.StatusCode != http.StatusBadRequest {
		t.Fatalf("digest mismatch status %d", res.StatusCode)
	}
	res.Body.Close()
	res = stage(data, "ad_1", "call_1", digest)
	if res.StatusCode != http.StatusOK {
		t.Fatalf("stage status %d", res.StatusCode)
	}
	var staged struct {
		StagedFileID string `json:"stagedFileId"`
		SHA256       string `json:"sha256"`
		Size         int64  `json:"size"`
	}
	if json.NewDecoder(res.Body).Decode(&staged) != nil || staged.StagedFileID == "" || staged.SHA256 != digest || staged.Size != int64(len(data)) {
		t.Fatalf("stage response: %+v", staged)
	}
	res.Body.Close()
	// The staged temp file is 0400 and consumed atomically by /v1/run.
	r.stagedMu.Lock()
	item := r.staged[staged.StagedFileID]
	r.stagedMu.Unlock()
	if info, err := os.Stat(item.path); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("staged mode: %v %v", info, err)
	}
	invoke := wire.AddonInvoke{ReqID: "call_1", InstallID: "ad_1", Version: "1.0.0", File: &wire.AddonFile{
		StagedFileID: staged.StagedFileID, Name: "a.xyz", Size: int64(len(data)), MaxBytes: 64, SHA256: digest,
	}}
	meta, size, cleanup, err := r.prepareInvokeFile(t.Context(), invoke)
	if err != nil || size != int64(len(data)) {
		t.Fatalf("prepare staged: %v size=%d", err, size)
	}
	var fileMeta struct {
		Path string `json:"path"`
		Name string `json:"name"`
		Size int64  `json:"size"`
	}
	if json.Unmarshal(meta, &fileMeta) != nil || fileMeta.Name != "a.xyz" || fileMeta.Size != int64(len(data)) {
		t.Fatalf("meta: %s", meta)
	}
	if info, err := os.Stat(fileMeta.Path); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("invoke temp mode: %v %v", info, err)
	}
	if _, _, _, err := r.prepareInvokeFile(t.Context(), invoke); err == nil {
		t.Fatal("staged file was consumed twice")
	}
	cleanup()
	if _, err := os.Stat(fileMeta.Path); !os.IsNotExist(err) {
		t.Fatalf("cleanup left file: %v", err)
	}
	// Oversize body is refused before reading it.
	bigReq := httptest.NewRequest(http.MethodPost, "/v1/stage-file", http.NoBody)
	bigReq.ContentLength = addonFileMaxBytes + 1
	bigReq.Header.Set("Authorization", "Bearer runner-secret")
	bigReq.Header.Set("X-Kite-Install-Id", "ad_1")
	bigReq.Header.Set("X-Kite-Call-Id", "call_2")
	bigReq.Header.Set("X-Kite-File-Sha256", digest)
	w := httptest.NewRecorder()
	r.stageFileHTTP(w, bigReq)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("oversize status %d", w.Code)
	}
	// Presigned downloads never reach loopback/private addresses.
	_, _, _, err = r.prepareInvokeFile(t.Context(), wire.AddonInvoke{ReqID: "call_3", InstallID: "ad_1", File: &wire.AddonFile{
		GetURL: "http://127.0.0.1:1/file", Name: "a.xyz", MaxBytes: 64, SHA256: digest,
	}})
	if err == nil {
		t.Fatal("loopback download was not rejected")
	}
}

func TestAddonFileHostCapabilityAndHandoff(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "user-alice", "m-file", "")
	dc.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
	install := addonInstall{ID: "ad_reader", Source: "official", InstalledBy: "user-alice", RunKind: "machine",
		RunMachineID: sql.NullString{String: "m-file", Valid: true}, CreatedAtMS: 1}
	_, handler := extractManifest(t)
	if err := a.addonFileHostReady(t.Context(), install); err == nil || mcpFailureCode(err) != "host_outdated" {
		t.Fatalf("old daemon should be host_outdated: %v", err)
	}
	dc.addonFileCap = true
	if err := a.addonFileHostReady(t.Context(), install); err != nil {
		t.Fatalf("ready daemon: %v", err)
	}
	// Same-machine extraction stages locally with no network descriptor.
	policy := &wire.WorkspacePolicy{AllowedRoots: nil}
	file, err := a.prepareAddonFileForHost(t.Context(), "user-alice", install, handler, "call_1", addonFileSource{
		Name: "a.xyz", LocalRoot: "/w", LocalRelPath: "a.xyz", Policy: policy, SourceMachine: "m-file",
	})
	if err != nil || file.Root != "/w" || file.RelPath != "a.xyz" || file.GetURL != "" || file.StagedFileID != "" || file.WorkspacePolicy != policy || file.MaxBytes != 64 {
		t.Fatalf("local staging: %+v %v", file, err)
	}
	other := install
	other.RunMachineID = sql.NullString{String: "m-other", Valid: true}
	if _, err := a.prepareAddonFileForHost(t.Context(), "user-alice", other, handler, "call_1", addonFileSource{
		Name: "a.xyz", LocalRoot: "/w", LocalRelPath: "a.xyz", Policy: policy, SourceMachine: "m-file",
	}); err == nil || mcpFailureCode(err) != "handler_not_installed" {
		t.Fatalf("cross-host session_file should be refused: %v", err)
	}
	// Relay-held bytes for a machine are served once by the single-use URL.
	payload := []byte("handoff payload")
	file, err = a.prepareAddonFileForHost(t.Context(), "user-alice", install, handler, "call_2", addonFileSource{Name: "a.xyz", Bytes: payload})
	if err != nil || !strings.HasPrefix(file.GetURL, "/v1/addon-files/") {
		t.Fatalf("machine handoff: %+v %v", file, err)
	}
	token := strings.TrimPrefix(file.GetURL, "/v1/addon-files/")
	router := gin.New()
	router.GET("/v1/addon-files/:token", a.httpAddonFileHandoff)
	for range 2 {
		w := httptest.NewRecorder()
		router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/addon-files/"+token, nil))
		if w.Code == http.StatusOK {
			if !bytes.Equal(w.Body.Bytes(), payload) {
				t.Fatalf("handoff body mismatch")
			}
		} else if w.Code != http.StatusNotFound {
			t.Fatalf("handoff status %d", w.Code)
		}
	}
	if got, _ := a.addonFileHandoffs.take(token); len(got.data) != 0 {
		t.Fatal("handoff token reusable")
	}
	// Cloud runner must advertise file.v1 or the call is host_outdated.
	runner := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if req.URL.Path == "/healthz" {
			w.Header().Set(wire.AddonRunnerCapsHeader, wire.AddonRunnerCapFetch)
			w.WriteHeader(http.StatusNoContent)
			return
		}
		w.WriteHeader(http.StatusNotFound)
	}))
	defer runner.Close()
	a.addonRunner.Store(&addonRunnerClient{url: runner.URL, token: "t", http: runner.Client()})
	cloud := install
	cloud.RunKind, cloud.RunMachineID = "cloud", sql.NullString{}
	if err := a.addonFileHostReady(t.Context(), cloud); err == nil || mcpFailureCode(err) != "host_outdated" {
		t.Fatalf("old runner should be host_outdated: %v", err)
	}
	// Modern runner stages bytes through POST /v1/stage-file, not /v1/run JSON.
	var stagedCalls int
	modern := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		switch req.URL.Path {
		case "/healthz":
			w.Header().Set(wire.AddonRunnerCapsHeader, wire.AddonRunnerCapFetch+","+wire.AddonRunnerCapFile)
			w.WriteHeader(http.StatusNoContent)
		case "/v1/stage-file":
			stagedCalls++
			body, _ := io.ReadAll(req.Body)
			sum := sha256.Sum256(body)
			_ = json.NewEncoder(w).Encode(map[string]any{"stagedFileId": "st_1", "sha256": hex.EncodeToString(sum[:]), "size": len(body)})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer modern.Close()
	a.addonRunner.Store(&addonRunnerClient{url: modern.URL, token: "t", http: modern.Client()})
	if err := a.addonFileHostReady(t.Context(), cloud); err != nil {
		t.Fatalf("modern runner: %v", err)
	}
	file, err = a.prepareAddonFileForHost(t.Context(), "user-alice", cloud, handler, "call_3", addonFileSource{
		Name: "a.xyz", Bytes: payload, SourceMachine: "m-file",
	})
	if err != nil || file.StagedFileID != "st_1" || file.GetURL != "" || file.Size != int64(len(payload)) || stagedCalls != 1 {
		t.Fatalf("cloud staging: %+v %v calls=%d", file, err, stagedCalls)
	}
	// The daemon-side call refuses a missing capability before sending anything.
	dc.addonFileCap = false
	if _, _, err := a.addonInvokeDaemon(t.Context(), install, mcpBinding{}, "read", wire.AddonInvoke{ReqID: "r", InstallID: install.ID, File: file}, nil, nil, nil); mcpFailureCode(err) != "host_outdated" {
		t.Fatalf("invoke old daemon: %v", err)
	}
}

func TestAddonExtractResultBudgetAndRedaction(t *testing.T) {
	manifest, handler := extractManifest(t)
	analysis := addonDispatch{manifest: manifest, definition: manifest.Tools[handler.ExtractTool], tool: handler.ExtractTool, fileHandler: true, en: true}
	small := json.RawMessage(`{"content":[{"type":"text","text":"see sk-proj-` + strings.Repeat("a1", 12) + `"}],"structuredContent":{"content":"see sk-proj-` + strings.Repeat("a1", 12) + `","nextOffset":12}}`)
	clean := boundAddonExtractResult(small, analysis.en, addonExtractResultMaxBytes, 0)
	if strings.Contains(string(clean), "sk-proj-") || !strings.Contains(string(clean), "[REDACTED") {
		t.Fatalf("secret not redacted: %s", clean)
	}
	large := map[string]any{
		"content":           []any{map[string]any{"type": "text", "text": strings.Repeat("文", 40000)}},
		"structuredContent": map[string]any{"content": strings.Repeat("文", 40000), "nextOffset": float64(100), "format": "text"},
	}
	raw, _ := json.Marshal(large)
	bounded := boundAddonExtractResult(raw, false, addonExtractResultMaxBytes, 100)
	if len(bounded) > addonExtractResultMaxBytes {
		t.Fatalf("bounded size %d > %d", len(bounded), addonExtractResultMaxBytes)
	}
	var parsed struct {
		Structured struct {
			NextOffset int64  `json:"nextOffset"`
			Content    string `json:"content"`
		} `json:"structuredContent"`
		Meta map[string]any `json:"_meta"`
	}
	if json.Unmarshal(bounded, &parsed) != nil || parsed.Structured.NextOffset <= 100 || parsed.Meta["kite/truncated"] != true {
		t.Fatalf("bounded result lost nextOffset: %s", bounded[:min(len(bounded), 400)])
	}
	// Parsing keeps all conversationFileRead fields from the extract tool output.
	out, err := parseAddonExtractOutput(json.RawMessage(`{"content":[{"type":"text","text":"source"}],"structuredContent":{"content":"正文","format":"text","truncated":true,"textTruncated":true,"nextOffset":65535,"size":100000}}`))
	if err != nil || out.Content != "正文" || !out.Truncated || !out.TextTruncated || out.NextOffset != 65535 || !out.HasNext || out.Size != 100000 {
		t.Fatalf("parse output: %+v %v", out, err)
	}
}

func TestAddonExtractToolPermissionAndArgs(t *testing.T) {
	manifest, _ := extractManifest(t)
	def := manifest.Tools["extract"]
	d := addonDispatch{install: addonInstall{ID: "ad_1", Source: "official"}, manifest: manifest, definition: def, tool: "extract",
		args: json.RawMessage(`{"source":"action_file","actionId":"tk_x","path":"报告/a.xyz","version":1}`), call: opsCall{ID: "call_1"}}
	if _, matched, err := aPrepareForbidden(t, d); !matched || mcpFailureCode(err) != "forbidden" {
		t.Fatalf("anonymous extract tool call: matched=%v err=%v", matched, err)
	}
	bad := d
	bad.args = json.RawMessage(`{"source":"other","path":"x"}`)
	if _, matched, err := aPrepareBadArgs(t, bad); !matched || mcpFailureCode(err) != "mcp_input_invalid" {
		t.Fatalf("bad args: matched=%v err=%v", matched, err)
	}
	_ = time.Second
	_ = context.Background
}

func aPrepareForbidden(t *testing.T, d addonDispatch) (*wire.AddonFile, bool, error) {
	t.Helper()
	a := newTestApp()
	return a.prepareAddonToolFile(t.Context(), d)
}

func aPrepareBadArgs(t *testing.T, d addonDispatch) (*wire.AddonFile, bool, error) {
	t.Helper()
	a := newTestApp()
	return a.prepareAddonToolFile(withAddonExtractCaller(t.Context(), addonExtractCaller{Member: "user-alice"}), d)
}
