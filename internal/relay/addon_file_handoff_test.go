package relay

import (
	"bytes"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/wire"
)

func extractManifest(t *testing.T) (*addon.Manifest, addon.AppFileHandler) {
	t.Helper()
	m, err := addon.Parse([]byte(`{"name":"reader","version":"1.0.0","description":"Reader plugin","extensions":{"com.lumenlan.kite":{"protocol":"1.5","toolPrefix":"reader","displayName":{"en":"Reader","zh":"读取器"},"description":{"en":"Reader","zh":"读取器"},"category":"other","hosts":[],"app":{"entry":"main","views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主"}},{"name":"doc","file":"com.lumenlan.kite/ui/doc.html","title":{"en":"Doc","zh":"文档"}}],"uses":["extract"],"fileHandlers":[{"view":"doc","extensions":[".xyz"],"maxBytes":64,"extractTool":"extract"}]},"tools":{"extract":{"server":"s","risk":"read","label":{"en":"Extract","zh":"提取"}}}}}}`), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"s":{"type":"stdio","command":"./bin/server"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return m, m.App.FileHandlers[0]
}
func mustNoErr(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}
func handoffJSON(t *testing.T, v any) json.RawMessage {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}
func TestAddonFileRunnerStageEndpoint(t *testing.T) {
	dir := t.TempDir()
	r := newPluginRunner("runner-secret", dir)
	srv := httptest.NewServer(r.routes())
	defer srv.Close()
	client, base := srv.Client(), srv.URL
	req, _ := http.NewRequest(http.MethodGet, base+"/healthz", nil)
	req.Header.Set("Authorization", "Bearer runner-secret")
	if res, err := client.Do(req); err != nil || res.StatusCode != http.StatusNoContent || !runnerFiles(res.Header) || !runnerFetches(res.Header) {
		t.Fatalf("healthz: %v %v", res, err)
	} else {
		res.Body.Close()
	}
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
	large := bytes.Repeat([]byte("0123456789abcdef"), 1<<16+1)
	sum := sha256.Sum256(large)
	digest := hex.EncodeToString(sum[:])
	if res := stage([]byte("x"), "ad_1", "call_bad", digest); res.StatusCode != http.StatusBadRequest {
		t.Fatalf("digest mismatch %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
	res := stage(large, "ad_1", "call_1", digest)
	var staged struct {
		StagedFileID, SHA256 string
		Size                 int64
	}
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&staged) != nil || staged.StagedFileID == "" || staged.SHA256 != digest || staged.Size != int64(len(large)) {
		t.Fatalf("stage: %d %+v", res.StatusCode, staged)
	}
	res.Body.Close()
	invoke := wire.AddonInvoke{ReqID: "call_1", InstallID: "ad_1", Version: "1.0.0", File: &wire.AddonFile{StagedFileID: staged.StagedFileID, Name: "a.xyz", Size: int64(len(large)), MaxBytes: 50 << 20, SHA256: digest}}
	meta, size, cleanup, err := r.prepareInvokeFile(t.Context(), invoke)
	var fileMeta struct {
		Path, Name string
		Size       int64
	}
	if err != nil || size != int64(len(large)) || json.Unmarshal(meta, &fileMeta) != nil || fileMeta.Name != "a.xyz" {
		t.Fatalf("prepare staged: %v %s", err, meta)
	}
	if got, err := os.ReadFile(fileMeta.Path); err != nil || !bytes.Equal(got, large) {
		t.Fatal("staged content mismatch")
	}
	if info, err := os.Stat(fileMeta.Path); err != nil || info.Mode().Perm() != 0o400 {
		t.Fatalf("invoke temp mode: %v %v", info, err)
	}
	if _, _, _, err := r.prepareInvokeFile(t.Context(), invoke); err == nil {
		t.Fatal("staged file consumed twice")
	}
	cleanup()
	if _, err := os.Stat(fileMeta.Path); !os.IsNotExist(err) {
		t.Fatal("cleanup left file")
	}
	if entries, _ := os.ReadDir(filepath.Join(dir, "staged")); len(entries) != 0 {
		t.Fatalf("staged dir not empty: %d", len(entries))
	}
	r.stagedMu.Lock()
	r.stagedActiveFiles = addonStagedMaxFiles
	r.stagedMu.Unlock()
	if res := stage([]byte("quota"), "ad_1", "call_quota", digest); res.StatusCode != http.StatusRequestEntityTooLarge {
		t.Fatalf("quota status %d", res.StatusCode)
	} else {
		res.Body.Close()
	}
	chunk := make([]byte, 100)
	chunkSum := sha256.Sum256(chunk)
	chunkReq := httptest.NewRequest(http.MethodPost, "/v1/stage-file", bytes.NewReader(chunk))
	chunkReq.ContentLength = -1
	chunkReq.Header.Set("Authorization", "Bearer runner-secret")
	chunkReq.Header.Set("X-Kite-Install-Id", "ad_1")
	chunkReq.Header.Set("X-Kite-Call-Id", "call_chunk")
	chunkReq.Header.Set("X-Kite-File-Sha256", hex.EncodeToString(chunkSum[:]))
	r.stagedMu.Lock()
	r.stagedActiveFiles, r.stagedActiveBytes = 0, addonStagedMaxBytes-10
	r.stagedCleanupAt = time.Time{}
	if r.stagedCleanup != nil {
		r.stagedCleanup.Stop()
		r.stagedCleanup = nil
	}
	r.stagedMu.Unlock()
	w := httptest.NewRecorder()
	r.stageFileHTTP(w, chunkReq)
	if w.Code != http.StatusRequestEntityTooLarge {
		t.Fatalf("chunked quota status %d", w.Code)
	}
	r.stagedMu.Lock()
	r.stagedActiveFiles, r.stagedActiveBytes = 0, 0
	r.stagedMu.Unlock()
	res = stage(large, "ad_1", "call_2", digest)
	json.NewDecoder(res.Body).Decode(&staged)
	res.Body.Close()
	bad := invoke
	bad.ReqID, bad.File = "call_2", &wire.AddonFile{StagedFileID: staged.StagedFileID, Name: "a.xyz", Size: int64(len(large)), MaxBytes: 50 << 20, SHA256: strings.Repeat("0", 64)}
	if _, _, _, err := r.prepareInvokeFile(t.Context(), bad); err == nil {
		t.Fatal("bad staged digest accepted")
	}
	r.stagedMu.Lock()
	activeFiles, activeBytes := r.stagedActiveFiles, r.stagedActiveBytes
	r.stagedActiveFiles, r.stagedActiveBytes = 0, 0
	r.stagedMu.Unlock()
	if activeFiles != 0 || activeBytes != 0 {
		t.Fatalf("failed prepare leaked quota: %d %d", activeFiles, activeBytes)
	}
	if err := os.WriteFile(filepath.Join(dir, "staged", ".left"), []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = newPluginRunner("runner-secret", dir)
	if _, err := os.Stat(filepath.Join(dir, "staged", ".left")); !os.IsNotExist(err) {
		t.Fatal("restart did not clean old staged files")
	}
	for _, file := range []*wire.AddonFile{
		{GetURL: "http://127.0.0.1:1/file", Name: "a.xyz", Size: 3, MaxBytes: 64, SHA256: digest},
		{GetURL: "https://example.invalid/file", Name: "a.xyz", Size: 3, MaxBytes: 64},
		{GetURL: "https://example.invalid/file", Name: "a.xyz", Size: 65, MaxBytes: 64, SHA256: digest},
	} {
		if _, _, _, err := r.prepareInvokeFile(t.Context(), wire.AddonInvoke{ReqID: "call_3", InstallID: "ad_1", File: file}); err == nil {
			t.Fatalf("unsafe GetURL accepted: %+v", file)
		}
	}
}
func TestAddonFileHostCapabilityAndHandoff(t *testing.T) {
	a := newTestApp()
	dc := seedOwnedMachine(a, "user-alice", "m-file", "")
	dc.addonHost = &wire.AddonHostHello{Platform: "linux-amd64"}
	install := addonInstall{ID: "ad_reader", Source: "official", InstalledBy: "user-alice", RunKind: "machine", RunMachineID: sql.NullString{String: "m-file", Valid: true}, CreatedAtMS: 1}
	_, handler := extractManifest(t)
	if err := a.addonFileHostReady(t.Context(), install); mcpFailureCode(err) != "host_outdated" {
		t.Fatalf("old daemon: %v", err)
	}
	dc.addonFileCap = true
	if err := a.addonFileHostReady(t.Context(), install); err != nil {
		t.Fatal(err)
	}
	policy := &wire.WorkspacePolicy{}
	file, err := a.prepareAddonFileForHost(t.Context(), "user-alice", install, handler, "call_1", addonFileSource{Name: "a.xyz", LocalRoot: "/w", LocalRelPath: "a.xyz", Policy: policy, SourceMachine: "m-file"})
	if err != nil || file.Root != "/w" || file.RelPath != "a.xyz" || file.MaxBytes != 64 {
		t.Fatalf("local staging: %+v %v", file, err)
	}
	other := install
	other.RunMachineID.String = "m-other"
	if _, err := a.prepareAddonFileForHost(t.Context(), "user-alice", other, handler, "call_1", addonFileSource{Name: "a.xyz", LocalRoot: "/w", LocalRelPath: "a.xyz", Policy: policy, SourceMachine: "m-file"}); mcpFailureCode(err) != "handler_not_installed" {
		t.Fatal("cross-host accepted")
	}
	payload := []byte("handoff payload")
	file, err = a.prepareAddonFileForHost(t.Context(), "user-alice", install, handler, "call_2", addonFileSource{Name: "a.xyz", Bytes: payload})
	if err != nil || !strings.HasPrefix(file.GetURL, "/v1/addon-files/") {
		t.Fatalf("machine handoff: %+v %v", file, err)
	}
	pathToken := strings.TrimPrefix(file.GetURL, "/v1/addon-files/")
	machineToken, _ := a.authn.(*memAuthn).IssueOwnedChecked("m-file", "user-alice", MachineScope{})
	_ = seedOwnedMachine(a, "user-alice", "m-other-handoff", "")
	otherToken, _ := a.authn.(*memAuthn).IssueOwnedChecked("m-other-handoff", "user-alice", MachineScope{})
	router := gin.New()
	router.GET("/v1/addon-files/:token", a.httpAddonFileHandoff)
	get := func(token, auth, installID, callID string) int {
		req := httptest.NewRequest(http.MethodGet, "/v1/addon-files/"+token, nil)
		if auth != "" {
			req.Header.Set("Authorization", "Bearer "+auth)
		}
		req.Header.Set("X-Kite-Install-Id", installID)
		req.Header.Set("X-Kite-Call-Id", callID)
		w := httptest.NewRecorder()
		router.ServeHTTP(w, req)
		if w.Code == http.StatusOK && !bytes.Equal(w.Body.Bytes(), payload) {
			t.Fatal("handoff body mismatch")
		}
		return w.Code
	}
	if get(pathToken, "", install.ID, "call_2") != http.StatusUnauthorized || get(pathToken, machineToken.Token, install.ID, "call_2") != http.StatusOK || get(pathToken, machineToken.Token, install.ID, "call_2") != http.StatusNotFound {
		t.Fatal("handoff auth/single-use failed")
	}
	file, _ = a.prepareAddonFileForHost(t.Context(), "user-alice", install, handler, "call_3", addonFileSource{Name: "a.xyz", Bytes: payload})
	pathToken = strings.TrimPrefix(file.GetURL, "/v1/addon-files/")
	if get(pathToken, otherToken.Token, install.ID, "call_3") != http.StatusNotFound || get(pathToken, machineToken.Token, install.ID, "call_3") != http.StatusOK {
		t.Fatal("wrong machine consumed ticket")
	}
	file, _ = a.prepareAddonFileForHost(t.Context(), "user-alice", install, handler, "call_4", addonFileSource{Name: "a.xyz", Bytes: payload})
	pathToken = strings.TrimPrefix(file.GetURL, "/v1/addon-files/")
	if get(pathToken, machineToken.Token, "ad_wrong", "call_4") != http.StatusNotFound || get(pathToken, machineToken.Token, install.ID, "call_4") != http.StatusNotFound {
		t.Fatal("failed binding did not revoke ticket")
	}
	var store addonFileHandoffStore
	for i := 0; i < addonFileHandoffMaxEntries; i++ {
		if !store.add(fmt.Sprintf("q%d", i), addonFileHandoff{data: []byte("x"), expires: time.Now().Add(time.Minute)}) {
			t.Fatalf("quota entry %d rejected", i)
		}
	}
	if store.add("over", addonFileHandoff{data: []byte("x"), expires: time.Now().Add(time.Minute)}) {
		t.Fatal("entry quota not enforced")
	}
	expiry := &addonFileHandoffStore{}
	expiry.add("old", addonFileHandoff{data: []byte("x"), expires: time.Now().Add(20 * time.Millisecond)})
	time.Sleep(60 * time.Millisecond)
	expiry.mu.Lock()
	idle := len(expiry.files)
	expiry.mu.Unlock()
	if idle != 0 {
		t.Fatalf("expired idle copy not purged: %d", idle)
	}
}

type resultEnvelope struct {
	Content []struct {
		Text string `json:"text"`
	} `json:"content"`
	Structured struct {
		Content    string `json:"content"`
		NextOffset *int64 `json:"nextOffset"`
		Truncated  bool   `json:"truncated"`
		ErrorCode  string `json:"errorCode"`
		Format     string `json:"format"`
	} `json:"structuredContent"`
	Meta map[string]any `json:"_meta"`
}

func parseResult(t *testing.T, raw json.RawMessage) resultEnvelope {
	t.Helper()
	var out resultEnvelope
	if json.Unmarshal(raw, &out) != nil {
		t.Fatalf("result not JSON: %s", raw[:min(len(raw), 200)])
	}
	return out
}
func TestAddonExtractResultBudgetAndRedaction(t *testing.T) {
	summary := json.RawMessage(`{"content":[{"type":"text","text":"summary"},{"type":"text","text":"display"}],"structuredContent":{"content":"真实正文 sk-proj-` + strings.Repeat("a1", 12) + `","format":"text","nextOffset":7,"extra":"sk-proj-` + strings.Repeat("b2", 12) + `"}}`)
	out := parseResult(t, boundAddonExtractResult(summary, false, addonExtractResultMaxBytes, 0))
	if !strings.HasPrefix(out.Structured.Content, "真实正文 [REDACTED") || *out.Structured.NextOffset != 7 || strings.Contains(string(handoffJSON(t, out)), "sk-proj") {
		t.Fatalf("summary/redaction: %+v", out)
	}
	page := func(content string) json.RawMessage {
		return handoffJSON(t, map[string]any{"content": []any{map[string]any{"type": "text", "text": "source"}, map[string]any{"type": "text", "text": "summary"}},
			"structuredContent": map[string]any{"content": content, "format": "text"}})
	}
	body := strings.Repeat("甲乙丙丁", 5000)
	first := parseResult(t, boundAddonExtractResult(page(body), false, addonExtractResultMaxBytes, 0))
	if len(handoffJSON(t, first)) > addonExtractResultMaxBytes || first.Structured.NextOffset == nil || !first.Structured.Truncated || first.Meta["kite/truncated"] != true {
		t.Fatalf("first truncated page: %+v", first)
	}
	cut := int(*first.Structured.NextOffset)
	second := parseResult(t, boundAddonExtractResult(page(body[cut:]), false, addonExtractResultMaxBytes, int64(cut)))
	if second.Structured.NextOffset != nil || second.Structured.Truncated || second.Structured.Content != body[cut:] || first.Structured.Content+second.Structured.Content != body {
		t.Fatal("two pages did not concatenate")
	}
	secretBody := "sk-proj-" + strings.Repeat("c3", 12) + " " + strings.Repeat("x", 20000) + " " + strings.Repeat("y", 60000)
	secretOut := boundAddonExtractResult(page(secretBody), false, 4096, 10)
	ps := parseResult(t, secretOut)
	if len(secretOut) > 4096 || bytes.Contains(secretOut, []byte("sk-proj")) || ps.Structured.NextOffset == nil || *ps.Structured.NextOffset <= 10 || !strings.Contains(ps.Structured.Content, "[REDACTED") {
		t.Fatalf("secret budget/redaction: len=%d %+v", len(secretOut), ps)
	}
	huge := handoffJSON(t, map[string]any{"content": []any{map[string]any{"type": "text", "text": "see body"}}, "structuredContent": map[string]any{"content": "body", "format": "text", "extra": strings.Repeat("x", 60000)}})
	trimmed := boundAddonExtractResult(huge, false, addonExtractResultMaxBytes, 0)
	if len(trimmed) > addonExtractResultMaxBytes || bytes.Contains(trimmed, []byte(`"extra"`)) || bytes.Contains(trimmed, []byte("kite/truncated")) {
		t.Fatalf("huge extra field leaked: %s", trimmed)
	}
	secret := "sk-proj-" + strings.Repeat("b2", 12)
	if got := redactAddonExtractJSON(json.RawMessage(`{"text":"` + secret + `"`)); bytes.Contains(got, []byte(secret)) || !bytes.Contains(got, []byte("[REDACTED")) {
		t.Fatalf("invalid JSON not redacted: %s", got)
	}
	o, err := parseAddonExtractOutput(json.RawMessage(`{"content":[{"type":"text","text":"source"}],"structuredContent":{"content":"正文","format":"text","truncated":true,"textTruncated":true,"nextOffset":65535,"size":100000}}`))
	if err != nil || o.Content != "正文" || !o.Truncated || !o.TextTruncated || o.NextOffset != 65535 || !o.HasNext || o.Size != 100000 {
		t.Fatalf("parse output: %+v %v", o, err)
	}
}
func TestAddonExtractToolGuards(t *testing.T) {
	a := newTestApp()
	manifest, _ := extractManifest(t)
	d := addonDispatch{install: addonInstall{ID: "ad_1", Source: "official", InstalledBy: "user-alice"}, manifest: manifest, definition: manifest.Tools["extract"], tool: "extract",
		args: json.RawMessage(`{"source":"action_file","actionId":"tk_x","path":"报告/a.xyz","version":1}`), call: opsCall{ID: "call_1"}}
	ctx := withAddonExtractCaller(t.Context(), addonExtractCaller{Member: "user-alice"})
	if _, matched, err := a.prepareAddonToolFile(t.Context(), &d); !matched || mcpFailureCode(err) != "forbidden" {
		t.Fatalf("anonymous extract: %v %v", matched, err)
	}
	if _, matched, err := a.prepareAddonToolFile(ctx, &d); !matched || mcpFailureCode(err) != "forbidden" {
		t.Fatalf("missing action: %v %v", matched, err)
	}
	if _, matched, err := a.prepareAddonToolFile(withAddonExtractCaller(t.Context(), addonExtractCaller{Member: "user-alice", AppInstallID: "ad_app"}), &d); !matched || mcpFailureCode(err) != "forbidden" {
		t.Fatalf("app extract: %v %v", matched, err)
	}
	bad := d
	bad.args = json.RawMessage(`{"source":"other","path":"x"}`)
	if _, matched, err := a.prepareAddonToolFile(ctx, &bad); !matched || mcpFailureCode(err) != "mcp_input_invalid" {
		t.Fatalf("bad args: %v %v", matched, err)
	}
	m, limits := multiExtractManifest(t)
	for ext, want := range limits {
		if h, ok := addonFileHandlerForToolExt(m, "extract_text", ext); !ok || h.MaxBytes != want {
			t.Fatalf("tool+ext %s: %+v", ext, h)
		}
	}
	if _, ok := addonFileHandlerForToolExt(m, "extract_text", ".txt"); ok || !addonManifestHasExtractTool(m, "extract_text") || addonManifestHasExtractTool(m, "other") {
		t.Fatal("extract classification wrong")
	}
}
func multiExtractManifest(t *testing.T) (*addon.Manifest, map[string]int64) {
	t.Helper()
	m, err := addon.Parse([]byte(`{"name":"multi","version":"1.0.0","description":"Multi","extensions":{"com.lumenlan.kite":{"protocol":"1.5","toolPrefix":"multi","displayName":{"en":"Multi","zh":"多"},"description":{"en":"Multi","zh":"多"},"category":"other","hosts":[],"app":{"entry":"main","views":[{"name":"main","file":"com.lumenlan.kite/ui/main.html","title":{"en":"Main","zh":"主"}},{"name":"doc","file":"com.lumenlan.kite/ui/doc.html","title":{"en":"Doc","zh":"文档"}}],"uses":["extract_text"],"fileHandlers":[{"view":"doc","extensions":[".docx"],"maxBytes":111,"extractTool":"extract_text"},{"view":"doc","extensions":[".pptx"],"maxBytes":222,"extractTool":"extract_text"},{"view":"doc","extensions":[".xlsx"],"maxBytes":333,"extractTool":"extract_text"}]},"tools":{"extract_text":{"server":"s","risk":"read","label":{"en":"Extract","zh":"提取"}}}}}}`), []byte(`{"$schema":"https://agent-plugins.org/schemas/1.0.0/mcp.schema.json","mcpServers":{"s":{"type":"stdio","command":"./bin/server"}}}`))
	if err != nil {
		t.Fatal(err)
	}
	return m, map[string]int64{".docx": 111, ".pptx": 222, ".xlsx": 333}
}
