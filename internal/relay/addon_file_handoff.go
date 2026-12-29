package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

// AddonFile is one file handed to a plugin call. Its hard limit matches the
// manifest handler limit and the sync/upload limits used by every topology.
const addonFileMaxBytes = int64(50 << 20)

// addonExtractResultMaxBytes leaves 16 KiB below the 64 KiB gateway cut so a
// page, its envelope and its source note always arrive complete.
const addonExtractResultMaxBytes = 48 << 10

const addonFileHandoffTTL = 60 * time.Second
const addonFileHandoffMaxBytes = int64(128 << 20)
const addonFileHandoffMaxEntries = 32

type addonFileHandlerMatch struct {
	install  addonInstall
	manifest *addon.Manifest
	handler  addon.AppFileHandler
}

func addonFileExt(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	ext := strings.ToLower(path.Ext(name))
	if ext == "." {
		return ""
	}
	return ext
}

func addonHandlerMatchesExt(h addon.AppFileHandler, ext string) bool {
	if ext == "" {
		return false
	}
	for _, candidate := range h.Extensions {
		if strings.EqualFold(candidate, ext) {
			return true
		}
	}
	return false
}

// addonFileHandlerMatches returns the handlers a member may use for name, newest
// install first. Only official signed packages or packages the member
// explicitly installed/activated take part in extraction.
func (a *App) addonFileHandlerMatches(ctx context.Context, owner, name string, extractOnly bool) ([]addonFileHandlerMatch, error) {
	if a.addons.db == nil || owner == "" {
		return nil, nil
	}
	installs, err := a.addons.listActiveFileHandlers(ctx, owner)
	if err != nil {
		return nil, err
	}
	ext := addonFileExt(name)
	var out []addonFileHandlerMatch
	for _, install := range installs {
		if install.Source != "official" && install.InstalledBy != owner {
			continue
		}
		manifest, err := install.manifest()
		if err != nil || manifest == nil || manifest.App == nil {
			continue
		}
		for _, handler := range manifest.App.FileHandlers {
			if !addonHandlerMatchesExt(handler, ext) {
				continue
			}
			if extractOnly && handler.ExtractTool == "" {
				continue
			}
			out = append(out, addonFileHandlerMatch{install: install, manifest: manifest, handler: handler})
			break
		}
	}
	// The store already orders by created_at_ms DESC, id ASC; keep an explicit
	// deterministic order even for in-memory test stores.
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].install.CreatedAtMS != out[j].install.CreatedAtMS {
			return out[i].install.CreatedAtMS > out[j].install.CreatedAtMS
		}
		return out[i].install.ID < out[j].install.ID
	})
	return out, nil
}

func addonFileHandlerForTool(manifest *addon.Manifest, tool string) (addon.AppFileHandler, bool) {
	if manifest == nil || manifest.App == nil || tool == "" {
		return addon.AppFileHandler{}, false
	}
	for _, handler := range manifest.App.FileHandlers {
		if handler.ExtractTool == tool {
			return handler, true
		}
	}
	return addon.AppFileHandler{}, false
}

func runnerFiles(header http.Header) bool {
	for value := range strings.SplitSeq(header.Get(wire.AddonRunnerCapsHeader), ",") {
		if strings.TrimSpace(value) == wire.AddonRunnerCapFile {
			return true
		}
	}
	return false
}

func (a *App) addonFileHostReady(ctx context.Context, install addonInstall) error {
	switch install.RunKind {
	case "machine":
		conn, online := a.hub.DaemonConn(install.RunMachineID.String)
		if !online || conn.addonHost == nil {
			return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		if !conn.addonFileCap {
			return addonProblem{Code: "host_outdated"}
		}
		return nil
	case "cloud":
		client := a.addonRunner.Load()
		if client == nil {
			return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		header, reached := client.health(ctx)
		if !reached {
			return addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		if !runnerFiles(header) {
			return addonProblem{Code: "host_outdated"}
		}
		return nil
	default:
		return addonProblem{Code: "host_outdated"}
	}
}

type addonFileHandoff struct {
	data      []byte
	expires   time.Time
	installID string
	callID    string
	machineID string
	sha256    string
}

type addonFileHandoffStore struct {
	mu    sync.Mutex
	files map[string]addonFileHandoff
}

func (s *addonFileHandoffStore) purgeLocked(now time.Time) {
	for key, item := range s.files {
		if !now.Before(item.expires) {
			delete(s.files, key)
		}
	}
}

// add stores a single-use handoff. It fails closed when the in-memory quota
// (entries or bytes) would be exceeded; expired entries are purged first.
func (s *addonFileHandoffStore) add(token string, f addonFileHandoff) bool {
	if token == "" || len(f.data) > int(addonFileHandoffMaxBytes) {
		return false
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.files == nil {
		s.files = make(map[string]addonFileHandoff)
	}
	now := time.Now()
	s.purgeLocked(now)
	if len(s.files) >= addonFileHandoffMaxEntries {
		return false
	}
	var total int64
	for _, item := range s.files {
		total += int64(len(item.data))
	}
	if total+int64(len(f.data)) > addonFileHandoffMaxBytes {
		return false
	}
	s.files[token] = f
	return true
}

func (s *addonFileHandoffStore) takeFor(token, machineID string) (addonFileHandoff, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[token]
	if !ok || f.machineID == "" || f.machineID != machineID {
		return addonFileHandoff{}, false
	}
	delete(s.files, token)
	if !time.Now().Before(f.expires) {
		return addonFileHandoff{}, false
	}
	return f, true
}

func (s *addonFileHandoffStore) take(token string) (addonFileHandoff, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[token]
	if !ok {
		return addonFileHandoff{}, false
	}
	delete(s.files, token)
	if !time.Now().Before(f.expires) {
		return addonFileHandoff{}, false
	}
	return f, true
}

func (a *App) storeAddonFileHandoff(install addonInstall, callID, name string, data []byte, digest string) (string, bool) {
	token := uuid.NewString() + uuid.NewString()
	token = strings.ReplaceAll(token, "-", "")
	machineID := install.RunMachineID.String
	if machineID == "" || !a.addonFileHandoffs.add(token, addonFileHandoff{data: bytes.Clone(data),
		expires: time.Now().Add(addonFileHandoffTTL), installID: install.ID, callID: callID, machineID: machineID, sha256: digest}) {
		return "", false
	}
	base := ""
	if a.cfg != nil {
		base = strings.TrimRight(a.cfg.WebAppBaseURL, "/")
	}
	return base + "/v1/addon-files/" + token, true
}

func (a *App) httpAddonFileHandoff(c *gin.Context) {
	machine, err := a.authn.Verify(bearerToken(c.Request))
	if err != nil || machine.MachineID == "" {
		c.Status(http.StatusUnauthorized)
		return
	}
	item, ok := a.addonFileHandoffs.takeFor(c.Param("token"), machine.MachineID)
	if !ok {
		c.JSON(http.StatusNotFound, gin.H{"code": "not_found"})
		return
	}
	c.Header("Content-Type", "application/octet-stream")
	c.Header("X-Content-Type-Options", "nosniff")
	c.Header("Cache-Control", "no-store")
	c.Header("X-Kite-File-Sha256", item.sha256)
	c.Header("Content-Length", fmt.Sprintf("%d", len(item.data)))
	c.Status(http.StatusOK)
	_, _ = c.Writer.Write(item.data)
}

type addonFileSource struct {
	Name          string
	Bytes         []byte
	LocalRoot     string
	LocalRelPath  string
	Policy        *wire.WorkspacePolicy
	SourceMachine string
}

func addonFileLimit(handler addon.AppFileHandler) int64 {
	limit := handler.MaxBytes
	if limit <= 0 || limit > addonFileMaxBytes {
		limit = addonFileMaxBytes
	}
	return limit
}

func (a *App) prepareAddonFileForHost(ctx context.Context, owner string, install addonInstall, handler addon.AppFileHandler,
	callID string, src addonFileSource) (*wire.AddonFile, error) {
	limit := addonFileLimit(handler)
	name := path.Base(strings.ReplaceAll(src.Name, "\\", "/"))
	if src.LocalRoot != "" {
		if src.SourceMachine != "" && (install.RunKind != "machine" || install.RunMachineID.String != src.SourceMachine) {
			return nil, addonProblem{Code: "handler_not_installed"}
		}
		if err := a.addonFileHostReady(ctx, install); err != nil {
			return nil, err
		}
		return &wire.AddonFile{Name: name, MaxBytes: limit, Root: src.LocalRoot, RelPath: src.LocalRelPath, WorkspacePolicy: src.Policy}, nil
	}
	if int64(len(src.Bytes)) > limit {
		return nil, addonProblem{Code: "file_too_large"}
	}
	sum := sha256.Sum256(src.Bytes)
	digest := hex.EncodeToString(sum[:])
	if callID == "" {
		callID = uuid.NewString()
	}
	switch install.RunKind {
	case "machine":
		if err := a.addonFileHostReady(ctx, install); err != nil {
			return nil, err
		}
		url, ok := a.storeAddonFileHandoff(install, callID, name, src.Bytes, digest)
		if !ok {
			return nil, addonProblem{Code: "file_too_large"}
		}
		return &wire.AddonFile{GetURL: url, Name: name, Size: int64(len(src.Bytes)), MaxBytes: limit, SHA256: digest}, nil
	case "cloud":
		if err := a.addonFileHostReady(ctx, install); err != nil {
			return nil, err
		}
		client := a.addonRunner.Load()
		if client == nil {
			return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		}
		stagedID, err := client.stageFile(ctx, install.ID, callID, src.Bytes, digest)
		if err != nil {
			return nil, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 1}
		}
		return &wire.AddonFile{StagedFileID: stagedID, Name: name, Size: int64(len(src.Bytes)), MaxBytes: limit, SHA256: digest}, nil
	default:
		return nil, addonProblem{Code: "host_outdated"}
	}
}

func (c *addonRunnerClient) stageFile(ctx context.Context, installID, callID string, data []byte, digest string) (string, error) {
	if int64(len(data)) > addonFileMaxBytes || installID == "" || callID == "" || digest == "" {
		return "", errors.New("invalid staged file")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+"/v1/stage-file", bytes.NewReader(data))
	if err != nil {
		return "", err
	}
	req.ContentLength = int64(len(data))
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/octet-stream")
	req.Header.Set("X-Kite-Install-Id", installID)
	req.Header.Set("X-Kite-Call-Id", callID)
	req.Header.Set("X-Kite-File-Sha256", digest)
	res, err := c.http.Do(req)
	if err != nil {
		return "", err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return "", errors.New("plugin runner rejected the staged file")
	}
	var out struct {
		StagedFileID string `json:"stagedFileId"`
		SHA256       string `json:"sha256"`
		Size         int64  `json:"size"`
	}
	if json.NewDecoder(io.LimitReader(res.Body, 4096)).Decode(&out) != nil || out.StagedFileID == "" ||
		!strings.EqualFold(out.SHA256, digest) || out.Size != int64(len(data)) {
		return "", errors.New("plugin runner rejected the staged file")
	}
	return out.StagedFileID, nil
}

// addonExtractCaller is the authenticated actor when an agent or application
// directly calls a handler's extract tool.
type addonExtractCaller struct {
	Member       string
	SessionID    string
	Machine      string
	AppInstallID string
}

type addonExtractCallerKey struct{}

func withAddonExtractCaller(ctx context.Context, c addonExtractCaller) context.Context {
	return context.WithValue(ctx, addonExtractCallerKey{}, c)
}

func addonExtractCallerOf(ctx context.Context, d addonDispatch) addonExtractCaller {
	if c, ok := ctx.Value(addonExtractCallerKey{}).(addonExtractCaller); ok && c.Member != "" {
		return c
	}
	return addonExtractCaller{Member: d.call.Member, SessionID: d.call.SessionID, AppInstallID: d.call.AppInstallID}
}

type addonExtractArgs struct {
	Source    string `json:"source"`
	ActionID  string `json:"actionId"`
	SessionID string `json:"sessionId"`
	Path      string `json:"path"`
	Version   int    `json:"version"`
	Offset    int64  `json:"offset"`
	Limit     int    `json:"limit"`
}

func parseAddonExtractArgs(raw json.RawMessage) (addonExtractArgs, error) {
	var in addonExtractArgs
	if len(raw) == 0 || json.Unmarshal(raw, &in) != nil {
		return in, addonProblem{Code: "mcp_input_invalid"}
	}
	if (in.Source != "action_file" && in.Source != "session_file") || in.Path == "" || in.Version < 0 || in.Offset < 0 || in.Limit < 0 {
		return in, addonProblem{Code: "mcp_input_invalid"}
	}
	return in, nil
}

func (a *App) prepareAddonToolFile(ctx context.Context, d addonDispatch) (*wire.AddonFile, bool, error) {
	handler, ok := addonFileHandlerForTool(d.manifest, d.tool)
	if !ok || handler.ExtractTool == "" {
		return nil, false, nil
	}
	in, err := parseAddonExtractArgs(d.args)
	if err != nil {
		return nil, true, err
	}
	caller := addonExtractCallerOf(ctx, d)
	if caller.Member == "" {
		return nil, true, addonProblem{Code: "forbidden"}
	}
	if d.definition.Server != "" {
		if server, exists := d.manifest.Servers[d.definition.Server]; exists && server.URL != "" {
			return nil, true, addonProblem{Code: "host_outdated"}
		}
	}
	var src addonFileSource
	switch in.Source {
	case "session_file":
		if caller.AppInstallID != "" {
			if allowed, err := a.appPermissionAllowed(ctx, caller.Member, caller.AppInstallID, "conversations"); err != nil || !allowed {
				return nil, true, addonProblem{Code: "forbidden"}
			}
		}
		lf, code := a.resolveConversationFileLocal(ctx, caller.Member, in.SessionID, in.Path)
		if code != "" {
			return nil, true, addonProblem{Code: "forbidden"}
		}
		src = addonFileSource{Name: lf.name, LocalRoot: lf.root, LocalRelPath: lf.rel, Policy: lf.policy, SourceMachine: lf.machine}
	case "action_file":
		if caller.AppInstallID != "" {
			if allowed, err := a.appPermissionAllowed(ctx, caller.Member, caller.AppInstallID, "action_files"); err != nil || !allowed {
				return nil, true, addonProblem{Code: "forbidden"}
			}
		}
		if in.ActionID == "" || !validDocPath(in.Path) {
			return nil, true, addonProblem{Code: "forbidden"}
		}
		if _, err := a.loadCodenameTask(ctx, caller.Member, in.ActionID); err != nil {
			return nil, true, addonProblem{Code: "forbidden"}
		}
		doc, found, err := a.actionDocAt(ctx, caller.Member, in.ActionID, in.Path, in.Version)
		if err != nil || !found {
			if err != nil {
				return nil, true, addonProblem{Code: "forbidden"}
			}
			return nil, true, addonProblem{Code: "not_found"}
		}
		src = addonFileSource{Name: doc.Path, Bytes: doc.Content}
	}
	// The handler only ever receives the extensions it declared. Direct calls
	// must not be able to feed .env or other unrelated files to an extractor.
	if !addonHandlerMatchesExt(handler, addonFileExt(src.Name)) {
		return nil, true, addonProblem{Code: "mcp_input_invalid"}
	}
	callID := d.invokeReqID
	if callID == "" {
		callID = d.call.ID
	}
	file, err := a.prepareAddonFileForHost(ctx, caller.Member, d.install, handler, callID, src)
	if err != nil {
		return nil, true, err
	}
	return file, true, nil
}

// addonExtractRequest is the transparent path-A delegation from
// kite_read_conversation_file to a trusted handler's extractTool.
type addonExtractRequest struct {
	Owner     string
	Install   addonInstall
	Manifest  *addon.Manifest
	Handler   addon.AppFileHandler
	Args      json.RawMessage
	File      *wire.AddonFile
	CallID    string
	SessionID string
	Offset    int64
	Limit     int
	English   bool
}

type addonExtractOutput struct {
	Content       string
	Format        string
	Truncated     bool
	TextTruncated bool
	NextOffset    int64
	HasNext       bool
	Size          int64
	ErrorCode     string
}

func (a *App) invokeAddonExtract(ctx context.Context, req addonExtractRequest) (addonExtractOutput, error) {
	var out addonExtractOutput
	if req.Manifest == nil || req.Handler.ExtractTool == "" {
		return out, addonProblem{Code: "handler_not_installed"}
	}
	if req.Handler.ExtractTool != "" {
		if def, ok := req.Manifest.Tools[req.Handler.ExtractTool]; ok && def.Server != "" {
			if server, exists := req.Manifest.Servers[def.Server]; exists && server.URL != "" {
				return out, addonProblem{Code: "host_outdated"}
			}
		}
	}
	definition, ok := req.Manifest.Tools[req.Handler.ExtractTool]
	if !ok {
		return out, addonProblem{Code: "handler_not_installed"}
	}
	timeout := definition.TimeoutSec
	if timeout == 0 {
		timeout = addon.DefaultTimeoutSec
	}
	callID := req.CallID
	if callID == "" {
		callID = uuid.NewString()
	}
	locale := "zh"
	if req.English {
		locale = "en"
	}
	var fileSize int64
	d := addonDispatch{
		install: req.Install, manifest: req.Manifest, definition: definition,
		call: opsCall{ID: callID, Member: req.Owner, SessionID: req.SessionID, Tool: req.Handler.ExtractTool},
		tool: req.Handler.ExtractTool, args: req.Args,
		meta:    map[string]any{"com.lumenlan.kite/callId": callID, "com.lumenlan.kite/locale": locale},
		timeout: timeout, en: req.English, file: req.File, fileHandler: true,
		fileSize: &fileSize, fileOffset: req.Offset, invokeReqID: callID,
	}
	attempt := a.dispatchAddonTool(ctx, d, mcpCredential{}, mcpBinding{})
	if attempt.err != nil {
		return out, attempt.err
	}
	out, err := parseAddonExtractOutput(attempt.safe)
	if err != nil {
		return out, err
	}
	if out.Size == 0 && fileSize > 0 {
		out.Size = fileSize
	}
	return out, nil
}

func parseAddonExtractOutput(raw json.RawMessage) (addonExtractOutput, error) {
	var out addonExtractOutput
	var envelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	if json.Unmarshal(raw, &envelope) != nil {
		return out, addonProblem{Code: "extract_failed"}
	}
	var structured struct {
		Content       string `json:"content"`
		Format        string `json:"format"`
		Truncated     bool   `json:"truncated"`
		TextTruncated bool   `json:"textTruncated"`
		NextOffset    *int64 `json:"nextOffset"`
		Size          int64  `json:"size"`
		ErrorCode     string `json:"errorCode"`
		Code          string `json:"code"`
	}
	parsed := false
	if len(envelope.Structured) > 0 && string(envelope.Structured) != "null" {
		if err := json.Unmarshal(envelope.Structured, &structured); err == nil && (structured.Content != "" || structured.ErrorCode != "" || structured.Code != "" || structured.Format != "" || structured.Truncated || structured.TextTruncated) {
			parsed = true
		}
	}
	var texts []string
	for _, block := range envelope.Content {
		if block.Type == "text" && block.Text != "" {
			texts = append(texts, block.Text)
		}
	}
	if !parsed && len(texts) > 0 {
		candidate := texts[len(texts)-1]
		if json.Unmarshal([]byte(candidate), &structured) == nil && (structured.Content != "" || structured.ErrorCode != "" || structured.Code != "" || structured.Format != "" || structured.Truncated || structured.TextTruncated) {
			parsed = true
		} else {
			// frameResult prepends a source line; keep every following block.
			if len(texts) > 1 {
				structured.Content = strings.Join(texts[1:], "\n")
			} else {
				structured.Content = candidate
			}
			parsed = true
		}
	}
	if !parsed {
		return out, addonProblem{Code: "extract_failed"}
	}
	out.Content = structured.Content
	out.Format = structured.Format
	out.Truncated = structured.Truncated
	out.TextTruncated = structured.TextTruncated
	out.Size = structured.Size
	if structured.ErrorCode != "" {
		out.ErrorCode = structured.ErrorCode
	} else if structured.Code != "" {
		out.ErrorCode = structured.Code
	}
	if structured.NextOffset != nil {
		out.NextOffset, out.HasNext = *structured.NextOffset, true
	}
	return out, nil
}

func redactAddonExtractJSON(raw json.RawMessage) json.RawMessage {
	var value any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if dec.Decode(&value) != nil {
		return redact.Bytes(raw)
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return redact.Bytes(raw)
	}
	var walk func(any) any
	walk = func(v any) any {
		switch x := v.(type) {
		case string:
			return redact.String(x)
		case []any:
			for i := range x {
				x[i] = walk(x[i])
			}
			return x
		case map[string]any:
			for key := range x {
				x[key] = walk(x[key])
			}
			return x
		default:
			return v
		}
	}
	clean, err := json.Marshal(walk(value))
	if err != nil {
		return redact.Bytes(raw)
	}
	return clean
}

func utf8Prefix(text string, n int) string {
	if n >= len(text) {
		return text
	}
	for n > 0 && n < len(text) && text[n]&0xc0 == 0x80 {
		n--
	}
	return text[:n]
}

// boundAddonExtractResult redacts secret-shaped content and keeps the whole
// encoded result within limit, preserving nextOffset when the plugin supplied
// one (and advancing it by the bytes actually kept when truncated).
func boundAddonExtractResult(raw json.RawMessage, en bool, limit int, offset int64) json.RawMessage {
	redacted := redactAddonExtractJSON(raw)
	if len(redacted) <= limit {
		return redacted
	}
	var envelope struct {
		Content []struct {
			Type string `json:"type"`
			Text string `json:"text"`
		} `json:"content"`
		Structured json.RawMessage `json:"structuredContent"`
		IsError    bool            `json:"isError"`
	}
	_ = json.Unmarshal(redacted, &envelope)
	source := ""
	var texts []string
	for i, block := range envelope.Content {
		if block.Type != "text" {
			continue
		}
		if i == 0 && len(block.Text) <= 4096 {
			source = block.Text
		} else {
			texts = append(texts, block.Text)
		}
	}
	var structured map[string]any
	if len(envelope.Structured) > 0 && envelope.Structured[0] == '{' {
		dec := json.NewDecoder(bytes.NewReader(envelope.Structured))
		dec.UseNumber()
		_ = dec.Decode(&structured)
	}
	structuredContent := ""
	if structured != nil {
		if value, ok := structured["content"].(string); ok {
			structuredContent = value
		}
	}
	payload := strings.Join(texts, "\n")
	if payload == "" {
		payload = structuredContent
	}
	if payload == "" {
		payload = string(envelope.Structured)
	}
	build := func(keep string, restricted, includeSource bool) json.RawMessage {
		content := []any{}
		if includeSource && source != "" {
			content = append(content, map[string]any{"type": "text", "text": source})
		}
		if keep != "" {
			content = append(content, map[string]any{"type": "text", "text": keep})
		}
		body := map[string]any{"content": content, "_meta": map[string]any{"kite/truncated": true}}
		if structured != nil {
			copyStructured := make(map[string]any, len(structured))
			if restricted {
				// Keep only the fields the conversation preview understands so
				// arbitrary plugin metadata cannot pierce the 48 KiB budget.
				for _, key := range []string{"content", "format", "truncated", "textTruncated", "nextOffset", "size", "errorCode", "code"} {
					value, ok := structured[key]
					if !ok {
						continue
					}
					if text, isString := value.(string); isString {
						value = utf8Prefix(text, 256)
					}
					copyStructured[key] = value
				}
			} else {
				for k, v := range structured {
					copyStructured[k] = v
				}
			}
			if _, ok := copyStructured["content"]; ok {
				copyStructured["content"] = keep
			}
			copyStructured["truncated"] = true
			if _, ok := copyStructured["nextOffset"]; ok {
				copyStructured["nextOffset"] = offset + int64(len(keep))
			}
			body["structuredContent"] = copyStructured
		}
		if envelope.IsError {
			body["isError"] = true
		}
		encoded, err := json.Marshal(body)
		if err != nil {
			return json.RawMessage(`{"content":[],"isError":true}`)
		}
		return encoded
	}
	restricted := len(build("", false, true)) > limit
	includeSource := true
	if restricted {
		if len(build("", true, true)) > limit {
			includeSource = false
		}
		if len(build("", true, includeSource)) > limit {
			minimal := json.RawMessage(`{"content":[],"_meta":{"kite/truncated":true}}`)
			if len(minimal) <= limit {
				return minimal
			}
			return json.RawMessage(`{}`)
		}
	}
	// Binary search the longest prefix that still fits.
	lo, hi := 0, len(payload)
	keep := ""
	for lo <= hi {
		mid := (lo + hi) / 2
		prefix := utf8Prefix(payload, mid)
		if len(build(prefix, restricted, includeSource)) <= limit {
			keep = prefix
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	result := build(keep, restricted, includeSource)
	if len(result) > limit {
		if minimal := json.RawMessage(`{"content":[],"_meta":{"kite/truncated":true}}`); len(minimal) <= limit {
			return minimal
		}
		return json.RawMessage(`{}`)
	}
	return result
}
