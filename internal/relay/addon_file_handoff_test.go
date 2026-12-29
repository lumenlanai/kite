package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/internal/convproj"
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
	// Presigned downloads never reach loopback/private addresses and require SHA/size.
	for _, file := range []*wire.AddonFile{
		{GetURL: "http://127.0.0.1:1/file", Name: "a.xyz", Size: 3, MaxBytes: 64, SHA256: digest},
		{GetURL: "https://example.invalid/file", Name: "a.xyz", Size: 3, MaxBytes: 64},
		{GetURL: "https://example.invalid/file", Name: "a.xyz", Size: 65, MaxBytes: 64, SHA256: digest},
	} {
		if _, _, _, err := r.prepareInvokeFile(t.Context(), wire.AddonInvoke{ReqID: "call_3", InstallID: "ad_1", File: file}); err == nil {
			t.Fatalf("unsafe GetURL accepted: %+v", file)
		}
	}
	// Staged cache has both entry and byte quotas; expired entries are swept.
	r.stagedMu.Lock()
	for i := 0; i < addonStagedMaxFiles; i++ {
		r.staged[fmt.Sprintf("full-%d", i)] = runnerStagedFile{expires: time.Now().Add(time.Minute), size: 1}
	}
	r.stagedMu.Unlock()
	res = stage(data, "ad_1", "call_quota", digest)
	if res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("staged quota status %d", res.StatusCode)
	}
	res.Body.Close()
	expiredPath := filepath.Join(dir, "expired-staged")
	if err := os.WriteFile(expiredPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	r.stagedMu.Lock()
	r.staged = map[string]runnerStagedFile{"old": {path: expiredPath, expires: time.Now().Add(-time.Second)}}
	r.stagedMu.Unlock()
	r.cleanupStaged(time.Now())
	if _, err := os.Stat(expiredPath); !os.IsNotExist(err) {
		t.Fatalf("expired staged file left: %v", err)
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
	pathToken := strings.TrimPrefix(file.GetURL, "/v1/addon-files/")
	machineToken, err := a.authn.(*memAuthn).IssueOwnedChecked("m-file", "user-alice", MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	_ = seedOwnedMachine(a, "user-alice", "m-other-handoff", "")
	otherToken, err := a.authn.(*memAuthn).IssueOwnedChecked("m-other-handoff", "user-alice", MachineScope{})
	if err != nil {
		t.Fatal(err)
	}
	router := gin.New()
	router.GET("/v1/addon-files/:token", a.httpAddonFileHandoff)
	// No bearer token is rejected before the single-use token is consumed.
	w := httptest.NewRecorder()
	router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/v1/addon-files/"+pathToken, nil))
	if w.Code != http.StatusUnauthorized {
		t.Fatalf("unauthenticated handoff status %d", w.Code)
	}
	// Another machine's daemon token cannot consume this handoff.
	wrongReq := httptest.NewRequest(http.MethodGet, "/v1/addon-files/"+pathToken, nil)
	wrongReq.Header.Set("Authorization", "Bearer "+otherToken.Token)
	w = httptest.NewRecorder()
	router.ServeHTTP(w, wrongReq)
	if w.Code != http.StatusNotFound {
		t.Fatalf("wrong-machine handoff status %d", w.Code)
	}
	for range 2 {
		req := httptest.NewRequest(http.MethodGet, "/v1/addon-files/"+pathToken, nil)
		req.Header.Set("Authorization", "Bearer "+machineToken.Token)
		w = httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code == http.StatusOK {
			if !bytes.Equal(w.Body.Bytes(), payload) {
				t.Fatalf("handoff body mismatch")
			}
		} else if w.Code != http.StatusNotFound {
			t.Fatalf("handoff status %d", w.Code)
		}
	}
	if got, _ := a.addonFileHandoffs.take(pathToken); len(got.data) != 0 {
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
	// A huge extra field inside structuredContent must not pierce the total budget.
	hugeExtra, _ := json.Marshal(map[string]any{
		"content": []any{map[string]any{"type": "text", "text": "see body"}},
		"structuredContent": map[string]any{
			"content": strings.Repeat("a", 200), "format": "text", "nextOffset": float64(200), "extra": strings.Repeat("x", 60000),
		},
	})
	trimmed := boundAddonExtractResult(hugeExtra, false, addonExtractResultMaxBytes, 0)
	if len(trimmed) > addonExtractResultMaxBytes {
		t.Fatalf("huge extra field pierced budget: %d > %d", len(trimmed), addonExtractResultMaxBytes)
	}
	if bytes.Contains(trimmed, []byte(`"extra"`)) {
		t.Fatalf("restricted structuredContent kept non-whitelisted field: %s", trimmed[:min(len(trimmed), 400)])
	}
	// Invalid JSON still goes through fail-closed byte redaction.
	secret := "sk-proj-" + strings.Repeat("b2", 12)
	invalid := json.RawMessage(`{"text":"` + secret + `"`)
	cleanInvalid := redactAddonExtractJSON(invalid)
	if bytes.Contains(cleanInvalid, []byte(secret)) || !bytes.Contains(cleanInvalid, []byte("[REDACTED")) {
		t.Fatalf("invalid JSON was passed through unredacted: %s", cleanInvalid)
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

func TestAddonExtractToolRejectsUndeclaredExtensions(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	a := newTestApp()
	dc := seedOwnedMachine(a, "user-alice", "m-file", "")
	store := &conversationFileStore{&localArchiveStore{base: t.TempDir()}}
	a.archiveStore = store
	repo := newMemArchiveRepo()
	a.archiveRepo = repo
	p := convproj.New(convproj.Options{SessionID: "s-extract", Vendor: convproj.VendorDSH})
	p.DSHUser("first", "attachment", 1000, "", "kite", nil, nil)
	rec := p.Record(convproj.RecordOptions{MachineID: "m-file", EndedAt: 2000, Complete: true})
	rec.Workspace = "/w"
	rec.Items[0].Attachments = []wire.ConvAttachment{
		{Kind: "file", Path: "/w/.kite-uploads/secret.env"},
		{Kind: "file", Path: "/w/.kite-uploads/readme.md"},
		{Kind: "file", Path: "/w/.kite-uploads/report.xyz"},
	}
	row := SessionArchive{ID: "arch_ext", SessionID: "s-extract", AccountID: "user-alice", MachineID: "m-file", Workspace: "/w",
		Status: archiveStatusArchived, StorageStatus: archiveStored, ArchivedAt: time.Now().UTC()}
	digest, err := a.putSessionRecord(ctx, row, rec)
	if err != nil {
		t.Fatal(err)
	}
	if err := repo.Save(ctx, row); err != nil {
		t.Fatal(err)
	}
	if err := repo.SetArchiveRecord(ctx, row, ArchiveRecordState{State: wire.ConvRecordStateReady, Source: wire.ConvRecordSourceNative,
		Version: 1, Items: len(rec.Items), Digest: digest, At: time.Now().UTC()}); err != nil {
		t.Fatal(err)
	}
	manifest, _ := extractManifest(t)
	def := manifest.Tools["extract"]
	caller := withAddonExtractCaller(ctx, addonExtractCaller{Member: "user-alice"})
	for _, path := range []string{"/w/.kite-uploads/secret.env", "/w/.kite-uploads/readme.md"} {
		d := addonDispatch{install: addonInstall{ID: "ad_1", Source: "official", InstalledBy: "user-alice", RunKind: "machine",
			RunMachineID: sql.NullString{String: "m-file", Valid: true}}, manifest: manifest, definition: def, tool: "extract",
			args: json.RawMessage(`{"source":"session_file","sessionId":"s-extract","path":"` + path + `"}`), call: opsCall{ID: "call_1", Member: "user-alice"}}
		if _, matched, err := a.prepareAddonToolFile(caller, d); !matched || mcpFailureCode(err) != "mcp_input_invalid" {
			t.Fatalf("undeclared extension %s: matched=%v err=%v", path, matched, err)
		}
	}
	if frames := collectDaemonFrames(dc); len(frames) != 0 {
		t.Fatalf("rejected extract sent daemon frames: %d", len(frames))
	}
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

func TestAddonFileHandoffStoreQuotaAndExpiry(t *testing.T) {
	var store addonFileHandoffStore
	future := time.Now().Add(time.Minute)
	for i := 0; i < addonFileHandoffMaxEntries; i++ {
		if !store.add(fmt.Sprintf("t%d", i), addonFileHandoff{data: []byte("x"), expires: future, machineID: "m"}) {
			t.Fatalf("entry %d unexpectedly rejected", i)
		}
	}
	if store.add("over", addonFileHandoff{data: []byte("x"), expires: future, machineID: "m"}) {
		t.Fatal("entry quota was not enforced")
	}
	if _, ok := store.takeFor("t1", "other"); ok {
		t.Fatal("wrong machine consumed handoff")
	}
	if _, ok := store.takeFor("t1", "m"); !ok {
		t.Fatal("wrong machine take consumed the valid entry")
	}
	// Expired entries are purged before new admissions.
	var expiryStore addonFileHandoffStore
	if !expiryStore.add("old", addonFileHandoff{data: []byte("x"), expires: time.Now().Add(-time.Second), machineID: "m"}) {
		t.Fatal("seed expired entry")
	}
	if !expiryStore.add("new", addonFileHandoff{data: []byte("x"), expires: future, machineID: "m"}) {
		t.Fatal("expired entry blocked new admission")
	}
	if _, ok := expiryStore.take("old"); ok {
		t.Fatal("expired entry was accepted")
	}
}
