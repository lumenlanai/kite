package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"path"
	"slices"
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

// conversationFileEnvelopeReserve leaves room for kite_read_conversation_file's
// wrapper fields after the extractor result itself was bounded.
const conversationFileEnvelopeReserve = 2048

const addonFileHandoffTTL = 60 * time.Second
const addonFileHandoffMaxBytes = int64(128 << 20)
const addonFileHandoffMaxEntries = 32

type addonFileHandlerMatch struct {
	install  addonInstall
	manifest *addon.Manifest
	handler  addon.AppFileHandler
	selected bool
}

// normalizeFileExtension accepts 2 to 16 bytes: a dot and [a-z0-9+_-].
func normalizeFileExtension(ext string) (string, bool) {
	ext = strings.ToLower(strings.TrimSpace(ext))
	if len(ext) < 2 || len(ext) > 16 || ext[0] != '.' || strings.Trim(ext[1:], "abcdefghijklmnopqrstuvwxyz0123456789+_-") != "" {
		return "", false
	}
	return ext, true
}

// manifestExtensions lists the file extensions a package opens.
func manifestExtensions(manifest *addon.Manifest) []any {
	var out []any
	if manifest != nil && manifest.App != nil {
		for _, handler := range manifest.App.FileHandlers {
			for _, ext := range handler.Extensions {
				out = append(out, strings.ToLower(ext))
			}
		}
	}
	return out
}

// fileHandlerChoices maps each extension the member chose to an install.
func (a *App) fileHandlerChoices(ctx context.Context, owner string) (map[string]string, error) {
	out := make(map[string]string)
	if a.addons.db == nil || owner == "" {
		return out, nil
	}
	rows, err := a.addons.db.QueryContext(ctx, "SELECT ext, install_id FROM addon_file_handler_prefs WHERE owner=? ORDER BY ext", owner)
	pairs, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) ([2]string, error) {
		var pair [2]string
		return pair, row.Scan(&pair[0], &pair[1])
	})
	for _, pair := range pairs {
		out[pair[0]] = pair[1]
	}
	return out, err
}

// fileHandlerChoice checks a requested choice. Choosing needs an active
// installation that opens the extension; undoing only needs it to be one's own.
func (a *App) fileHandlerChoice(ctx context.Context, owner, installID, ext string, selected bool) (addonInstall, string, error) {
	ext, ok := normalizeFileExtension(ext)
	if !ok {
		return addonInstall{}, "", addonProblem{Code: "mcp_input_invalid", Field: "extension"}
	}
	install, err := a.addons.getInstall(ctx, installID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && (install.Scope != "user" || install.ScopeID != owner) {
		return install, ext, addonProblem{Code: "not_found"}
	}
	if err != nil || !selected {
		return install, ext, err
	}
	if !addonOpensExtension(install, ext) {
		return install, ext, addonProblem{Code: "mcp_input_invalid", Field: "extension"}
	}
	return install, ext, nil
}

func addonOpensExtension(install addonInstall, ext string) bool {
	manifest, err := install.manifest()
	return err == nil && install.State == "active" && slices.Contains(manifestExtensions(manifest), any(ext))
}

func (a *App) setFileHandlerSelected(ctx context.Context, owner, installID, ext string, selected bool) error {
	_, ext, err := a.fileHandlerChoice(ctx, owner, installID, ext, selected)
	if err != nil {
		return err
	}
	if !selected {
		_, err = a.addons.db.ExecContext(ctx, "DELETE FROM addon_file_handler_prefs WHERE owner=? AND ext=? AND install_id=?",
			owner, ext, installID)
		return err
	}
	// The row is locked and judged again, so an uninstall, a pause or an update
	// in between cannot leave a choice it no longer allows.
	tx, err := a.addons.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	current, err := scanAddonInstall(tx.QueryRowContext(ctx,
		"SELECT "+addonInstallColumns+" FROM addon_installs WHERE id=? FOR UPDATE", installID))
	if errors.Is(err, sql.ErrNoRows) {
		return addonProblem{Code: "not_found"}
	} else if err != nil {
		return err
	}
	if !addonOpensExtension(current, ext) {
		return addonProblem{Code: "mcp_input_invalid", Field: "extension"}
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO addon_file_handler_prefs (owner, ext, install_id, updated_at_ms) VALUES (?,?,?,?)
		ON DUPLICATE KEY UPDATE install_id=VALUES(install_id), updated_at_ms=VALUES(updated_at_ms)`,
		owner, ext, installID, mcpNow()); err != nil {
		return err
	}
	return tx.Commit()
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

// addonFileHandlerMatches returns active handlers a member may use for name.
// Automatic extraction trusts official packages and handlers the member
// explicitly selected for this extension; explicit selections sort first,
// then newest install, then id. Source-machine filtering happens by callers
// before the final arbitration.
func (a *App) addonFileHandlerMatches(ctx context.Context, owner, name string, extractOnly bool) ([]addonFileHandlerMatch, error) {
	if a.addons.db == nil || owner == "" {
		return nil, nil
	}
	installs, err := a.addons.listActiveFileHandlers(ctx, owner)
	if err != nil {
		return nil, err
	}
	ext := addonFileExt(name)
	choices, err := a.fileHandlerChoices(ctx, owner)
	if err != nil {
		return nil, err
	}
	var out []addonFileHandlerMatch
	for _, install := range installs {
		official := install.Source == "official" || install.Source == "builtin"
		selected := choices[ext] == install.ID
		if !official && !selected {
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
			out = append(out, addonFileHandlerMatch{install: install, manifest: manifest, handler: handler, selected: selected})
			break
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].selected != out[j].selected {
			return out[i].selected
		}
		if out[i].install.CreatedAtMS != out[j].install.CreatedAtMS {
			return out[i].install.CreatedAtMS > out[j].install.CreatedAtMS
		}
		return out[i].install.ID < out[j].install.ID
	})
	return out, nil
}

func addonManifestHasExtractTool(manifest *addon.Manifest, tool string) bool {
	if manifest == nil || manifest.App == nil || tool == "" {
		return false
	}
	for _, handler := range manifest.App.FileHandlers {
		if handler.ExtractTool == tool {
			return true
		}
	}
	return false
}

func addonFileHandlerForToolExt(manifest *addon.Manifest, tool, ext string) (addon.AppFileHandler, bool) {
	if manifest == nil || manifest.App == nil || tool == "" || ext == "" {
		return addon.AppFileHandler{}, false
	}
	for _, handler := range manifest.App.FileHandlers {
		if handler.ExtractTool == tool && addonHandlerMatchesExt(handler, ext) {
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
	owner     string
	installID string
	callID    string
	machineID string
	sha256    string
}

type addonFileHandoffStore struct {
	mu      sync.Mutex
	files   map[string]addonFileHandoff
	timer   *time.Timer
	timerAt time.Time
}

func (s *addonFileHandoffStore) purgeLocked(now time.Time) {
	for key, item := range s.files {
		if !now.Before(item.expires) {
			delete(s.files, key)
		}
	}
}

func (s *addonFileHandoffStore) scheduleLocked() {
	var earliest time.Time
	for _, item := range s.files {
		if earliest.IsZero() || item.expires.Before(earliest) {
			earliest = item.expires
		}
	}
	if earliest.IsZero() || s.timer != nil && !earliest.Before(s.timerAt) {
		return
	}
	if s.timer != nil {
		s.timer.Stop()
	}
	delay := time.Until(earliest)
	if delay < 0 {
		delay = 0
	}
	s.timerAt = earliest
	// poll-ok: expiry timer is only the idle safety net; add/take also purge.
	s.timer = time.AfterFunc(delay, func() {
		s.mu.Lock()
		defer s.mu.Unlock()
		s.purgeLocked(time.Now())
		s.timer = nil
		// poll-ok: reschedule for the next unexpired handoff, if any.
		s.scheduleLocked()
	})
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
	// poll-ok: schedule expiry purge for idle copies.
	s.scheduleLocked()
	return true
}

func (s *addonFileHandoffStore) takeFor(token, machineID, owner, installID, callID string) (addonFileHandoff, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	f, ok := s.files[token]
	if !ok || f.machineID == "" || f.machineID != machineID || f.owner == "" || f.owner != owner {
		return addonFileHandoff{}, false
	}
	if f.installID != installID || f.callID != callID {
		delete(s.files, token)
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

func (a *App) storeAddonFileHandoff(owner string, install addonInstall, callID, name string, data []byte, digest string) (string, bool) {
	token := uuid.NewString() + uuid.NewString()
	token = strings.ReplaceAll(token, "-", "")
	machineID := install.RunMachineID.String
	if machineID == "" || owner == "" || !a.addonFileHandoffs.add(token, addonFileHandoff{data: bytes.Clone(data),
		expires: time.Now().Add(addonFileHandoffTTL), owner: owner, installID: install.ID, callID: callID, machineID: machineID, sha256: digest}) {
		return "", false
	}
	return "/v1/addon-files/" + token, true
}

func (a *App) httpAddonFileHandoff(c *gin.Context) {
	machine, err := a.authn.Verify(bearerToken(c.Request))
	if err != nil || machine.MachineID == "" {
		c.Status(http.StatusUnauthorized)
		return
	}
	item, ok := a.addonFileHandoffs.takeFor(c.Param("token"), machine.MachineID, machine.Owner,
		strings.TrimSpace(c.GetHeader("X-Kite-Install-Id")), strings.TrimSpace(c.GetHeader("X-Kite-Call-Id")))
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
		url, ok := a.storeAddonFileHandoff(owner, install, callID, name, src.Bytes, digest)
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

func (a *App) prepareAddonToolFile(ctx context.Context, d *addonDispatch) (*wire.AddonFile, bool, error) {
	if !addonManifestHasExtractTool(d.manifest, d.tool) {
		return nil, false, nil
	}
	caller := addonExtractCallerOf(ctx, *d)
	// Applications never receive file bodies through extraction: linked files
	// and conversations grant metadata/limited views, not arbitrary text. Their
	// arguments are not even read.
	if caller.AppInstallID != "" || caller.Member == "" {
		return nil, true, addonProblem{Code: "forbidden"}
	}
	in, err := parseAddonExtractArgs(d.args)
	if err != nil {
		return nil, true, err
	}
	if d.definition.Server != "" {
		if server, exists := d.manifest.Servers[d.definition.Server]; exists && server.URL != "" {
			return nil, true, addonProblem{Code: "host_outdated"}
		}
	}
	var src addonFileSource
	switch in.Source {
	case "session_file":
		lf, code := a.resolveConversationFileLocal(ctx, caller.Member, in.SessionID, in.Path)
		if code != "" {
			return nil, true, addonProblem{Code: "forbidden"}
		}
		src = addonFileSource{Name: lf.name, LocalRoot: lf.root, LocalRelPath: lf.rel, Policy: lf.policy, SourceMachine: lf.machine}
	case "action_file":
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
	// One tool may serve several extensions; resolve by (tool, verified suffix)
	// only after the source file and its extension are known.
	handler, ok := addonFileHandlerForToolExt(d.manifest, d.tool, addonFileExt(src.Name))
	if !ok {
		return nil, true, addonProblem{Code: "mcp_input_invalid"}
	}
	callID := d.invokeReqID
	if callID == "" {
		callID = d.call.ID
	}
	install := d.install
	if install.multiTarget() {
		target, err := a.resolveAddonTarget(ctx, install, src.SourceMachine, true)
		if err != nil {
			return nil, true, err
		}
		d.targetMachineID, install.RunMachineID = target, mcpNullableString(target)
	}
	file, err := a.prepareAddonFileForHost(ctx, caller.Member, install, handler, callID, src)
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
	Target    string // the computer, when the plugin runs on several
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
		fileResultLimit: addonExtractResultMaxBytes - conversationFileEnvelopeReserve,
		targetMachineID: req.Target,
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
	var walkValue func(any) any
	walkValue = func(v any) any {
		switch x := v.(type) {
		case string:
			return redact.String(x)
		case []any:
			for i := range x {
				x[i] = walkValue(x[i])
			}
			return x
		case map[string]any:
			out := make(map[string]any, len(x))
			for key, item := range x {
				out[redact.String(key)] = walkValue(item)
			}
			return out
		default:
			return v
		}
	}
	clean, err := json.Marshal(walkValue(value))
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

type extractEnvelope struct {
	body, source, format, errorCode, code string
	truncated, textTruncated, isError     bool
	hasNext                               bool
	nextOffset                            int64
	size                                  int64
	hasSize, hasStructured                bool
}

func jsonInt64(v any) (int64, bool) {
	switch n := v.(type) {
	case json.Number:
		value, err := n.Int64()
		return value, err == nil
	case float64:
		return int64(n), n == float64(int64(n))
	}
	return 0, false
}

func decodeExtractEnvelope(raw json.RawMessage) (extractEnvelope, bool) {
	var out extractEnvelope
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	var root map[string]any
	if dec.Decode(&root) != nil {
		return out, false
	}
	var trailing any
	if dec.Decode(&trailing) != io.EOF {
		return out, false
	}
	if value, ok := root["isError"].(bool); ok {
		out.isError = value
	}
	var blocks []string
	if list, ok := root["content"].([]any); ok {
		for _, item := range list {
			block, ok := item.(map[string]any)
			if !ok || block["type"] != "text" {
				continue
			}
			if text, ok := block["text"].(string); ok && text != "" {
				blocks = append(blocks, text)
			}
		}
	}
	structured, _ := root["structuredContent"].(map[string]any)
	if structured != nil {
		out.hasStructured = true
		if text, ok := structured["content"].(string); ok {
			out.body = text
		}
		if text, ok := structured["format"].(string); ok {
			out.format = text
		}
		if value, ok := structured["truncated"].(bool); ok {
			out.truncated = value
		}
		if value, ok := structured["textTruncated"].(bool); ok {
			out.textTruncated = value
		}
		if value, ok := jsonInt64(structured["nextOffset"]); ok {
			out.nextOffset, out.hasNext = value, true
		}
		if value, ok := jsonInt64(structured["size"]); ok {
			out.size, out.hasSize = value, true
		}
		if text, ok := structured["errorCode"].(string); ok {
			out.errorCode = text
		}
		if text, ok := structured["code"].(string); ok {
			out.code = text
		}
	}
	if out.body == "" {
		switch {
		case len(blocks) > 1:
			out.source = blocks[0]
			out.body = strings.Join(blocks[1:], "\n")
		case len(blocks) == 1:
			out.body = blocks[0]
		}
	} else if len(blocks) > 0 && (len(blocks) > 1 || blocks[0] != out.body) {
		out.source = blocks[0]
	}
	return out, true
}

// boundAddonExtractResult normalizes the extraction envelope to defined fields,
// redacts every decoded string after decoding, and keeps the final encoded
// JSON within limit. structuredContent.content is authoritative body text;
// truncation preserves a traceable source offset instead of counting redacted
// bytes.
func boundAddonExtractResult(raw json.RawMessage, _ bool, limit int, offset int64) json.RawMessage {
	env, ok := decodeExtractEnvelope(raw)
	if !ok {
		redacted := redact.Bytes(raw)
		if len(redacted) <= limit {
			return redacted
		}
		return minimalExtractEnvelope(limit)
	}
	fullRedactedBody := redact.String(env.body)
	build := func(body string, truncated bool, next *int64) json.RawMessage {
		content := []any{}
		if env.source != "" {
			content = append(content, map[string]any{"type": "text", "text": redact.String(env.source)})
		}
		structured := map[string]any{}
		if body != "" || env.hasStructured {
			structured["content"] = body
		}
		if env.format != "" {
			structured["format"] = redact.String(env.format)
		}
		if truncated || env.truncated {
			structured["truncated"] = true
		}
		if env.textTruncated {
			structured["textTruncated"] = true
		}
		if next != nil {
			structured["nextOffset"] = *next
		}
		if env.hasSize {
			structured["size"] = env.size
		}
		if env.errorCode != "" {
			structured["errorCode"] = redact.String(env.errorCode)
		}
		if env.code != "" {
			structured["code"] = redact.String(env.code)
		}
		envelope := map[string]any{"content": content, "structuredContent": structured}
		if env.isError {
			envelope["isError"] = true
		}
		if truncated {
			envelope["_meta"] = map[string]any{"kite/truncated": true}
		}
		encoded, err := json.Marshal(envelope)
		if err != nil {
			return minimalExtractEnvelope(limit)
		}
		return encoded
	}
	var originalNext *int64
	if env.hasNext {
		n := env.nextOffset
		originalNext = &n
	}
	if full := build(fullRedactedBody, false, originalNext); len(full) <= limit {
		return full
	}
	// Find the largest redacted output prefix that fits, then map it back to a
	// source prefix so nextOffset counts source bytes, not replacement bytes.
	lo, hi := 0, len(env.body)
	bestLen := -1
	for lo <= hi {
		mid := (lo + hi) / 2
		prefix := utf8Prefix(env.body, mid)
		body := redact.String(prefix)
		next := offset + int64(len(prefix))
		if len(build(body, true, &next)) <= limit {
			bestLen = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if bestLen < 0 {
		bestLen = 0
	}
	// Avoid cutting a secret pattern in half: the redacted prefix must itself
	// be a prefix of the fully redacted body.
	candidate := utf8Prefix(env.body, bestLen)
	for candidate != "" && !strings.HasPrefix(fullRedactedBody, redact.String(candidate)) {
		candidate = utf8Prefix(candidate, len(candidate)-1)
	}
	next := offset + int64(len(candidate))
	result := build(redact.String(candidate), true, &next)
	if len(result) > limit {
		return minimalExtractEnvelope(limit)
	}
	return result
}

func minimalExtractEnvelope(limit int) json.RawMessage {
	for _, raw := range []json.RawMessage{
		json.RawMessage(`{"content":[],"_meta":{"kite/truncated":true},"structuredContent":{"content":"","truncated":true}}`),
		json.RawMessage(`{"content":[],"_meta":{"kite/truncated":true}}`),
		json.RawMessage(`{}`),
	} {
		if len(raw) <= limit {
			return raw
		}
	}
	return json.RawMessage(`{}`)
}
