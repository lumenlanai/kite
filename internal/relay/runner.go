package relay

import (
	"bytes"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/netip"
	"net/url"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/google/uuid"

	"github.com/lumenlanai/kite/internal/relay/addon"
	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/wire"
)

type addonRunnerRequest struct {
	Source      wire.PluginSource `json:"source"`
	Prepare     wire.AddonPrepare `json:"prepare"`
	Invoke      *wire.AddonInvoke `json:"invoke"`
	Credentials json.RawMessage   `json:"credentials,omitempty"`
	// FetchCredentials is for requests the runner sends itself; a runner
	// without that ability does not declare it and is never sent this.
	FetchCredentials *addonRunnerFetch `json:"fetchCredentials,omitempty"`
}

// addonRunnerFetch means the same as wire.AddonFetch, with the token in place
// of the sealed envelope.
type addonRunnerFetch struct {
	Hosts  []string        `json:"hosts"`
	Header string          `json:"header"`
	Prefix string          `json:"prefix"`
	Value  json.RawMessage `json:"value"` // a JSON string, like each credentials value
}

type addonRunnerResponse struct {
	Result wire.AddonResult `json:"result"`
}

type addonRunnerPrepareRequest struct {
	Source  wire.PluginSource `json:"source"`
	Prepare wire.AddonPrepare `json:"prepare"`
}

type addonRunnerPrepareResponse struct {
	Ready  *wire.AddonReady  `json:"ready,omitempty"`
	Failed *wire.AddonFailed `json:"failed,omitempty"`
}

type runnerPackage struct {
	root, digest, manifestSHA string
	specs                     map[string]addonhost.Spec
	tools                     map[string]json.RawMessage
}

// pluginRunner keeps prepared packages. mu guards only the two maps: downloads,
// unpacking, process start and tools/list run outside it, and concurrent
// preparations of one key share a single attempt.
const (
	addonStageReadTimeout = 5 * time.Minute
	addonStagedMaxFiles   = 64
	addonStagedMaxBytes   = int64(256 << 20)
)

type runnerStagedFile struct {
	installID string
	callID    string
	sha256    string
	size      int64
	path      string
	expires   time.Time
}

type pluginRunner struct {
	app               *App
	token             string
	host              *addonhost.Host
	mu                sync.Mutex
	packages          map[addonhost.Key]runnerPackage
	preparing         map[addonhost.Key]*runnerPreparation
	stagedMu          sync.Mutex
	staged            map[string]runnerStagedFile
	stagedCleanup     *time.Timer
	stagedCleanupAt   time.Time
	stagedActiveFiles int
	stagedActiveBytes int64
}

type runnerPreparation struct {
	done    chan struct{}
	cancel  context.CancelFunc
	stopped bool
	err     error
}

func newPluginRunner(token, directory string) *pluginRunner {
	app := &App{cfg: &Config{addonDir: directory}}
	app.addons.download = officialAddonDownloadClient()
	// Nothing is prepared yet: unpacked packages on disk are left from an
	// earlier run.
	_ = os.RemoveAll(filepath.Join(directory, "packages"))
	_ = os.RemoveAll(filepath.Join(directory, "staged"))
	// Requests sent for cloud plugins must not reach this deployment's network.
	host := addonhost.New(addonhost.Options{AllowAddress: func(ip netip.Addr) bool {
		return dialpolicy.AllowedUpstream(ip, false, nil)
	}})
	return &pluginRunner{app: app, token: token, host: host,
		packages: make(map[addonhost.Key]runnerPackage), preparing: make(map[addonhost.Key]*runnerPreparation),
		staged: make(map[string]runnerStagedFile)}
}

func (r *pluginRunner) routes() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", func(w http.ResponseWriter, req *http.Request) {
		if r.authorized(w, req) {
			r.cleanupStaged(time.Now())
			w.Header().Set(wire.AddonRunnerCapsHeader, wire.AddonRunnerCapFetch+","+wire.AddonRunnerCapFile)
			w.WriteHeader(http.StatusNoContent)
		}
	})
	mux.HandleFunc("POST /v1/stage-file", r.stageFileHTTP)
	mux.HandleFunc("POST /v1/prepare", r.prepareHTTP)
	mux.HandleFunc("POST /v1/run", r.run)
	mux.HandleFunc("POST /v1/stop", r.stop)
	mux.HandleFunc("GET /v1/inventory", r.inventoryHTTP)
	return mux
}

func (r *pluginRunner) authorized(w http.ResponseWriter, request *http.Request) bool {
	if r.token == "" || subtle.ConstantTimeCompare([]byte(r.token), []byte(bearerToken(request))) != 1 {
		w.WriteHeader(http.StatusUnauthorized)
		return false
	}
	return true
}

func addonRunnerKeyPart(value string) bool {
	return value != "" && len(value) <= 64 && value != "." && value != ".." &&
		filepath.IsLocal(value) && !strings.ContainsAny(value, "/\\:\x00")
}

func (r *pluginRunner) run(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	var input addonRunnerRequest
	if err := json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&input); err != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	defer clear(input.Credentials)
	if input.FetchCredentials != nil {
		defer clear(input.FetchCredentials.Value)
	}
	prep := input.Prepare
	if code := addonRunnerPrepareStatus(input.Source, prep); code != 0 {
		w.WriteHeader(code)
		return
	}
	if input.Invoke == nil || input.Invoke.ReqID == "" || input.Invoke.InstallID != prep.InstallID || input.Invoke.Version != prep.Version ||
		!strings.EqualFold(input.Invoke.PackageSha256, prep.Artifact.SHA256) || input.Invoke.BudgetMs < 1 || input.Invoke.BudgetMs > 60000 {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	deadline := time.Now().Add(time.Duration(input.Invoke.BudgetMs) * time.Millisecond)
	timeout := time.Duration(input.Invoke.TimeoutMs) * time.Millisecond
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version, PackageSHA256: strings.ToLower(prep.Artifact.SHA256)}
	var pkg runnerPackage
	var err error
	// The budget is checked before preparing and again before running: a call
	// that cannot finish before the relay settles it does not start.
	if time.Until(deadline) >= timeout {
		pkg, err = r.prepare(req.Context(), key, prep)
	}
	var response addonRunnerResponse
	switch {
	case time.Until(deadline) < timeout || req.Context().Err() != nil:
		// Too late to finish before the relay settles the call: do not run it.
		response.Result = wire.AddonResult{ReqID: input.Invoke.ReqID, Code: "plugin_unavailable", RetryAfterSec: 1}
	case err != nil:
		response.Result = runnerPrepareResult(input.Invoke.ReqID, err)
	default:
		response.Result = r.invoke(req.Context(), key, pkg, *input.Invoke, input.Credentials, input.FetchCredentials)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

func (r *pluginRunner) stageFileHTTP(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	query := req.URL.Query()
	installID := strings.TrimSpace(firstNonEmpty(req.Header.Get("X-Kite-Install-Id"), firstNonEmpty(query.Get("installId"), query.Get("install_id"))))
	callID := strings.TrimSpace(firstNonEmpty(req.Header.Get("X-Kite-Call-Id"), firstNonEmpty(query.Get("callId"), query.Get("call_id"))))
	digest := strings.ToLower(strings.TrimSpace(firstNonEmpty(req.Header.Get("X-Kite-File-Sha256"), firstNonEmpty(req.Header.Get("X-Kite-Sha256"), firstNonEmpty(query.Get("sha256"), query.Get("digest"))))))
	if !addonRunnerKeyPart(installID) || !addonRunnerKeyPart(callID) || !addonDigest(digest) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if req.ContentLength > addonFileMaxBytes {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	// The server's 10s ReadTimeout is for small JSON calls; a 50 MiB upload
	// gets its own bounded window instead of being cut off mid-transfer.
	if rc := http.NewResponseController(w); rc != nil {
		_ = rc.SetReadDeadline(time.Now().Add(addonStageReadTimeout))
	}
	known := req.ContentLength >= 0
	reserved := req.ContentLength
	if reserved < 0 {
		reserved = 0
	}
	if !r.reserveStaged(1, reserved) {
		w.WriteHeader(http.StatusRequestEntityTooLarge)
		return
	}
	dir := filepath.Join(r.app.cfg.addonDir, "staged")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		r.releaseStaged(1, reserved)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	tmp, err := os.CreateTemp(dir, ".stage-*")
	if err != nil {
		r.releaseStaged(1, reserved)
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	tmpName := tmp.Name()
	released := false
	cleanup := func() {
		if released {
			return
		}
		released = true
		_ = tmp.Close()
		_ = os.Remove(tmpName)
		r.releaseStaged(1, reserved)
	}
	hash := sha256.New()
	body := http.MaxBytesReader(w, req.Body, addonFileMaxBytes+1)
	var size int64
	tooLarge := false
	var ioErr error
	buf := make([]byte, 32<<10)
	for {
		n, readErr := body.Read(buf)
		if n > 0 {
			chunk := int64(n)
			if size+chunk > addonFileMaxBytes {
				tooLarge = true
				break
			}
			if size+chunk > reserved {
				extra := size + chunk - reserved
				if !r.reserveStaged(0, extra) {
					tooLarge = true
					break
				}
				reserved += extra
			}
			if _, err := tmp.Write(buf[:n]); err != nil {
				ioErr = err
				break
			}
			_, _ = hash.Write(buf[:n])
			size += chunk
		}
		if readErr == io.EOF {
			break
		}
		if readErr != nil {
			ioErr = readErr
			break
		}
	}
	if tooLarge || ioErr != nil {
		cleanup()
		var tooBig *http.MaxBytesError
		if tooLarge || errors.As(ioErr, &tooBig) {
			w.WriteHeader(http.StatusRequestEntityTooLarge)
		} else {
			w.WriteHeader(http.StatusBadRequest)
		}
		return
	}
	if known && size != req.ContentLength {
		cleanup()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if reserved > size {
		r.releaseStaged(0, reserved-size)
		reserved = size
	}
	if hex.EncodeToString(hash.Sum(nil)) != digest {
		cleanup()
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	if err := tmp.Chmod(0o400); err != nil {
		cleanup()
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	if err := tmp.Close(); err != nil {
		cleanup()
		w.WriteHeader(http.StatusInternalServerError)
		return
	}
	id := uuid.NewString()
	now := time.Now()
	r.stagedMu.Lock()
	if r.staged == nil {
		r.staged = make(map[string]runnerStagedFile)
	}
	r.staged[id] = runnerStagedFile{installID: installID, callID: callID, sha256: digest, size: size, path: tmpName, expires: now.Add(time.Minute)}
	// poll-ok: staged file expires after one minute; stage/take/healthz also sweep immediately.
	r.scheduleStagedCleanupLocked()
	r.stagedMu.Unlock()
	released = true // ownership moved to the staged map
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]any{"stagedFileId": id, "sha256": digest, "size": size})
}

func (r *pluginRunner) reserveStaged(files int, bytes int64) bool {
	r.stagedMu.Lock()
	defer r.stagedMu.Unlock()
	r.cleanupStagedLocked(time.Now())
	if r.stagedActiveFiles+files > addonStagedMaxFiles || r.stagedActiveBytes+bytes > addonStagedMaxBytes {
		return false
	}
	r.stagedActiveFiles += files
	r.stagedActiveBytes += bytes
	return true
}

func (r *pluginRunner) releaseStaged(files int, bytes int64) {
	r.stagedMu.Lock()
	r.releaseStagedLocked(files, bytes)
	r.stagedMu.Unlock()
}

func (r *pluginRunner) releaseStagedLocked(files int, bytes int64) {
	r.stagedActiveFiles = max(0, r.stagedActiveFiles-files)
	r.stagedActiveBytes = max(0, r.stagedActiveBytes-bytes)
}

func (r *pluginRunner) cleanupStagedLocked(now time.Time) {
	for key, item := range r.staged {
		if !now.Before(item.expires) {
			if err := os.Remove(item.path); err == nil || os.IsNotExist(err) {
				delete(r.staged, key)
				r.releaseStagedLocked(1, item.size)
			}
		}
	}
}

func (r *pluginRunner) scheduleStagedCleanupLocked() {
	var earliest time.Time
	for _, item := range r.staged {
		if earliest.IsZero() || item.expires.Before(earliest) {
			earliest = item.expires
		}
	}
	if earliest.IsZero() || r.stagedCleanup != nil && !earliest.Before(r.stagedCleanupAt) {
		return
	}
	if r.stagedCleanup != nil {
		r.stagedCleanup.Stop()
	}
	delay := time.Until(earliest)
	if delay < 0 {
		delay = 0
	}
	r.stagedCleanupAt = earliest
	// poll-ok: timer only bounds how long an expired staged file can stay on disk.
	r.stagedCleanup = time.AfterFunc(delay, func() {
		now := time.Now()
		r.stagedMu.Lock()
		r.cleanupStagedLocked(now)
		r.stagedCleanup = nil
		// poll-ok: reschedule only while staged entries remain.
		r.scheduleStagedCleanupLocked()
		r.stagedMu.Unlock()
	})
}

func (r *pluginRunner) cleanupStaged(now time.Time) {
	r.stagedMu.Lock()
	r.cleanupStagedLocked(now)
	r.stagedMu.Unlock()
}

func (r *pluginRunner) takeStagedFile(id string) (runnerStagedFile, bool) {
	r.stagedMu.Lock()
	defer r.stagedMu.Unlock()
	now := time.Now()
	r.cleanupStagedLocked(now)
	item, ok := r.staged[id]
	if !ok {
		return runnerStagedFile{}, false
	}
	delete(r.staged, id)
	if !now.Before(item.expires) {
		if err := os.Remove(item.path); err == nil || os.IsNotExist(err) {
			r.releaseStagedLocked(1, item.size)
		}
		return runnerStagedFile{}, false
	}
	return item, true
}

func (r *pluginRunner) discardStagedFile(item runnerStagedFile) {
	if err := os.Remove(item.path); err == nil || os.IsNotExist(err) {
		r.releaseStaged(1, item.size)
	}
}

func (r *pluginRunner) prepareInvokeFile(ctx context.Context, call wire.AddonInvoke) (json.RawMessage, int64, func(), error) {
	noop := func() {}
	f := call.File
	if f == nil {
		return nil, 0, noop, nil
	}
	if f.MaxBytes <= 0 || f.MaxBytes > addonFileMaxBytes {
		return nil, 0, noop, errors.New("invalid file limit")
	}
	limit := min(f.MaxBytes, addonFileMaxBytes)
	var filePath string
	var size int64
	var cleanup func()
	switch {
	case f.StagedFileID != "":
		item, ok := r.takeStagedFile(f.StagedFileID)
		if !ok || item.installID != call.InstallID || item.callID != call.ReqID ||
			!strings.EqualFold(item.sha256, f.SHA256) || item.size > limit || item.size != f.Size {
			if ok {
				r.discardStagedFile(item)
			}
			return nil, 0, noop, errors.New("invalid staged file")
		}
		filePath, size = item.path, item.size
		cleanup = func() {
			if err := os.Remove(filePath); err == nil || os.IsNotExist(err) {
				r.releaseStaged(1, item.size)
			}
		}
	case f.GetURL != "":
		var err error
		filePath, size, err = r.downloadInvokeFile(ctx, f, limit)
		if err != nil {
			return nil, 0, noop, err
		}
		cleanup = func() { _ = os.Remove(filePath) }
	default:
		return nil, 0, noop, errors.New("missing file source")
	}
	meta, err := json.Marshal(map[string]any{"path": filePath, "name": f.Name, "size": size})
	if err != nil {
		cleanup()
		return nil, 0, noop, err
	}
	return meta, size, cleanup, nil
}

func (r *pluginRunner) downloadInvokeFile(ctx context.Context, f *wire.AddonFile, limit int64) (string, int64, error) {
	if f.SHA256 == "" || !addonDigest(f.SHA256) {
		return "", 0, errors.New("missing file digest")
	}
	if f.Size < 0 || f.Size > limit {
		return "", 0, errors.New("file too large")
	}
	dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
		host, _, err := net.SplitHostPort(address)
		if err != nil {
			return err
		}
		ip, err := netip.ParseAddr(host)
		if err != nil || !dialpolicy.AllowedUpstream(ip, false, nil) {
			return errors.New("file address rejected")
		}
		return nil
	}}
	transport := &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: 10 * time.Second}
	defer transport.CloseIdleConnections()
	client := &http.Client{Transport: transport, CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, f.GetURL, nil)
	if err != nil || req.URL.Scheme != "https" {
		return "", 0, errors.New("invalid file address")
	}
	res, err := client.Do(req)
	if err != nil {
		return "", 0, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK || res.ContentLength > limit || res.ContentLength >= 0 && res.ContentLength != f.Size {
		return "", 0, errors.New("file download failed")
	}
	dir := filepath.Join(r.app.cfg.addonDir, "staged")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(dir, ".download-*")
	if err != nil {
		return "", 0, err
	}
	tmpName := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(tmpName)
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(res.Body, limit+1))
	if err != nil || size > limit || size != f.Size || !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), f.SHA256) {
		cleanup()
		return "", 0, errors.New("file download invalid")
	}
	if err := tmp.Chmod(0o400); err != nil {
		cleanup()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(tmpName)
		return "", 0, err
	}
	return tmpName, size, nil
}

func addonRunnerPrepareStatus(source wire.PluginSource, prep wire.AddonPrepare) int {
	if source != "official" || !prep.Signed {
		return http.StatusForbidden
	}
	origin, err := url.Parse(prep.Artifact.URL)
	if err != nil || !officialAddonOrigin(origin) || !addonRunnerKeyPart(prep.InstallID) ||
		!addonRunnerKeyPart(prep.Version) || prep.Name == "" || prep.PrepareID == "" ||
		!addonhost.ValidManifestSHA256(prep.ManifestSHA256) || !addonDigest(prep.Artifact.SHA256) {
		return http.StatusBadRequest
	}
	return 0
}

func (r *pluginRunner) prepareHTTP(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	var input addonRunnerPrepareRequest
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 1<<20)).Decode(&input) != nil {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	prep := input.Prepare
	if code := addonRunnerPrepareStatus(input.Source, prep); code != 0 {
		w.WriteHeader(code)
		return
	}
	pkg, err := r.prepare(req.Context(), addonhost.Key{InstallID: prep.InstallID, Version: prep.Version, PackageSHA256: strings.ToLower(prep.Artifact.SHA256)}, prep)
	var response addonRunnerPrepareResponse
	packageSha := strings.ToLower(prep.Artifact.SHA256)
	if err == nil {
		response.Ready = &wire.AddonReady{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version,
			PackageSha256: packageSha, Tools: pkg.tools}
	} else {
		code, retryAfter := addonhost.PrepareFailure(err)
		response.Failed = &wire.AddonFailed{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version,
			PackageSha256: packageSha, Code: code, RetryAfterSec: retryAfter}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(response)
}

// runnerPrepareResult answers a call whose package could not be prepared. The
// call never ran.
func runnerPrepareResult(reqID string, err error) wire.AddonResult {
	code, retryAfter := addonhost.PrepareFailure(err)
	switch code {
	case "plugin_package_mismatch", "package_missing":
		return wire.AddonResult{ReqID: reqID, Code: code}
	default:
		return wire.AddonResult{ReqID: reqID, Code: "plugin_unavailable", RetryAfterSec: max(retryAfter, 1)}
	}
}

func (r *pluginRunner) inventoryHTTP(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	inv := wire.AddonInventory{Held: []wire.AddonHeld{}, Data: []string{}}
	r.mu.Lock()
	for key := range r.packages {
		if len(inv.Held) == addonInventoryLimit {
			break
		}
		inv.Held = append(inv.Held, wire.AddonHeld{InstallID: key.InstallID, Version: key.Version, PackageSha256: key.PackageSHA256})
	}
	r.mu.Unlock()
	entries, _ := os.ReadDir(filepath.Join(r.app.cfg.addonDir, "data"))
	for _, entry := range entries {
		if len(inv.Data) == addonInventoryLimit {
			break
		}
		if entry.IsDir() && addonRunnerKeyPart(entry.Name()) {
			inv.Data = append(inv.Data, entry.Name())
		}
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(inv)
}

// prepare returns the prepared package for key, preparing it once if needed.
// Callers of the same key wait for one attempt; each waiter still honours its
// own context.
func (r *pluginRunner) prepare(ctx context.Context, key addonhost.Key, prep wire.AddonPrepare) (runnerPackage, error) {
	for {
		r.mu.Lock()
		if current, ok := r.packages[key]; ok {
			r.mu.Unlock()
			if current.digest != prep.Artifact.SHA256 || current.manifestSHA != prep.ManifestSHA256 {
				return runnerPackage{}, &addonhost.CallError{Code: "plugin_package_mismatch"}
			}
			return current, nil
		}
		if pending := r.preparing[key]; pending != nil {
			r.mu.Unlock()
			select {
			case <-pending.done:
			case <-ctx.Done():
				return runnerPackage{}, ctx.Err()
			}
			// A failure of the shared attempt is this caller's answer too,
			// unless that attempt only ended because its own caller left.
			if pending.err != nil && !errors.Is(pending.err, context.Canceled) && !errors.Is(pending.err, context.DeadlineExceeded) {
				return runnerPackage{}, pending.err
			}
			continue
		}
		loadCtx, cancel := context.WithCancel(ctx)
		pending := &runnerPreparation{done: make(chan struct{}), cancel: cancel}
		r.preparing[key] = pending
		r.mu.Unlock()
		pkg, err := r.load(loadCtx, key, prep)
		cancel()
		r.mu.Lock()
		delete(r.preparing, key)
		stopped := pending.stopped
		switch {
		case err == nil && stopped:
			pending.err = &addonhost.CallError{Code: "plugin_unavailable", RetryAfterSec: 1}
		case err == nil:
			r.packages[key] = pkg
		default:
			pending.err = err
		}
		close(pending.done)
		r.mu.Unlock()
		if err == nil && stopped {
			r.host.Stop(key)
			_ = os.RemoveAll(pkg.root)
			return runnerPackage{}, pending.err
		}
		return pkg, err
	}
}

// load downloads, unpacks and starts a package. It holds no runner lock.
func (r *pluginRunner) load(ctx context.Context, key addonhost.Key, prep wire.AddonPrepare) (runnerPackage, error) {
	artifact := addon.Artifact{URL: prep.Artifact.URL, SHA256: prep.Artifact.SHA256}
	archive, err := r.app.readAddonArtifact(ctx, artifact)
	if err != nil {
		var problem addonProblem
		if errors.As(err, &problem) && problem.Code == "plugin_package_mismatch" {
			return runnerPackage{}, &addonhost.CallError{Code: "plugin_package_mismatch"}
		}
		return runnerPackage{}, &addonhost.CallError{Code: "package_missing"}
	}
	root, err := addonhost.Unpack(ctx, archive, artifact.SHA256, filepath.Join(r.app.cfg.addonDir, "packages"))
	if err != nil {
		return runnerPackage{}, err
	}
	data := filepath.Join(r.app.cfg.addonDir, "data", key.InstallID)
	ready := false
	defer func() {
		if !ready {
			r.host.Stop(key)
			_ = os.RemoveAll(root)
		}
	}()
	if err := os.MkdirAll(data, 0700); err != nil {
		return runnerPackage{}, &addonhost.CallError{Code: "host_storage_failed"}
	}
	specs, err := addonhost.PackageServers(root, data, prep.Name, prep.Version, prep.ManifestSHA256)
	if err != nil || len(specs) == 0 {
		return runnerPackage{}, &addonhost.CallError{Code: "plugin_package_mismatch"}
	}
	tools := make(map[string]json.RawMessage, len(specs))
	for name, spec := range specs {
		serverKey := key
		serverKey.Server = name
		result, err := r.host.Prepare(ctx, serverKey, spec)
		if err != nil {
			return runnerPackage{}, err
		}
		tools[name] = result
	}
	ready = true
	return runnerPackage{root: root, digest: artifact.SHA256, manifestSHA: prep.ManifestSHA256, specs: specs, tools: tools}, nil
}

// invoke runs one call. It clears the token in fetch before returning.
func (r *pluginRunner) invoke(ctx context.Context, key addonhost.Key, pkg runnerPackage, call wire.AddonInvoke,
	credentials json.RawMessage, fetch *addonRunnerFetch) wire.AddonResult {
	if fetch != nil {
		defer clear(fetch.Value)
	}
	result := wire.AddonResult{ReqID: call.ReqID}
	spec, ok := pkg.specs[call.Server]
	if !ok || call.InstallID != key.InstallID || call.Version != key.Version ||
		call.TimeoutMs <= 0 || call.TimeoutMs > 45000 || call.SealedCredentials != nil ||
		call.Fetch != nil || fetch != nil && len(credentials) > 0 {
		result.Code = "mcp_input_invalid"
		return result
	}
	fileMeta, fileSize, cleanupFile, fileErr := r.prepareInvokeFile(ctx, call)
	if fileErr != nil {
		result.Code = "mcp_input_invalid"
		return result
	}
	defer cleanupFile()
	if call.File != nil {
		result.FileSize = fileSize
	}
	key.Server = call.Server
	var meta map[string]json.RawMessage
	if json.Unmarshal(call.Meta, &meta) != nil || meta == nil {
		result.Code = "mcp_input_invalid"
		return result
	}
	secrets, merged, err := runnerCredentials(meta[addonCredentialsMeta], credentials)
	defer func() {
		for _, value := range secrets {
			clear(value)
		}
		clear(merged)
	}()
	if err != nil {
		result.Code = "mcp_input_invalid"
		return result
	}
	if merged != nil {
		meta[addonCredentialsMeta] = merged
	}
	if fileMeta != nil {
		meta[wire.AddonFileMetaKey] = fileMeta
	}
	metaJSON, err := json.Marshal(meta)
	if err != nil {
		result.Code = "mcp_input_invalid"
		return result
	}
	defer clear(metaJSON)
	var grant *addonhost.Fetch
	if fetch != nil {
		token, ok := addonhost.JSONString(fetch.Value)
		defer clear(token)
		if !ok || len(token) == 0 {
			result.Code = "mcp_input_invalid"
			return result
		}
		grant = &addonhost.Fetch{Hosts: fetch.Hosts, Header: fetch.Header, Prefix: fetch.Prefix, Token: token}
	}
	result.Result, err = r.host.Call(ctx, key, spec, addonhost.Request{Tool: call.Tool, Arguments: call.Arguments,
		Meta: metaJSON, Timeout: time.Duration(call.TimeoutMs) * time.Millisecond, Secrets: secrets, Fetch: grant})
	result.CredentialRejected = grant != nil && grant.Rejected()
	if err != nil {
		var hostErr *addonhost.CallError
		switch {
		case errors.As(err, &hostErr) && hostErr.Dispatched:
			result.Code = "ops_outcome_unknown"
		case errors.As(err, &hostErr):
			result.Code, result.RetryAfterSec = hostErr.Code, hostErr.RetryAfterSec
		default:
			result.Code, result.RetryAfterSec = "plugin_unavailable", 1
		}
	}
	return result
}

// runnerCredentials merges the plain fields sent in meta with the secret fields
// from the request body into the one object the plugin reads. The secret values
// come back separately for stderr masking.
func runnerCredentials(plain, secret json.RawMessage) (secrets [][]byte, merged json.RawMessage, err error) {
	if len(secret) == 0 {
		return nil, nil, nil
	}
	fields := make(map[string]json.RawMessage)
	if len(plain) != 0 && string(plain) != "null" && json.Unmarshal(plain, &fields) != nil {
		return nil, nil, errors.New("invalid plugin metadata")
	}
	var values map[string]json.RawMessage
	if json.Unmarshal(secret, &values) != nil {
		return nil, nil, errors.New("invalid plugin credentials")
	}
	defer func() {
		for _, raw := range values {
			clear(raw)
		}
	}()
	for name, raw := range values {
		value, ok := addonhost.JSONString(raw)
		if !ok {
			return secrets, nil, errors.New("invalid plugin credentials")
		}
		secrets = append(secrets, value)
		fields[name] = raw
	}
	merged, err = json.Marshal(fields)
	return secrets, merged, err
}

func (r *pluginRunner) stop(w http.ResponseWriter, req *http.Request) {
	if !r.authorized(w, req) {
		return
	}
	var input wire.AddonStop
	if json.NewDecoder(http.MaxBytesReader(w, req.Body, 4096)).Decode(&input) != nil ||
		!addonRunnerKeyPart(input.InstallID) || input.Version != "" && !addonRunnerKeyPart(input.Version) ||
		input.PackageSha256 != "" && !addonDigest(input.PackageSha256) {
		w.WriteHeader(http.StatusBadRequest)
		return
	}
	matches := func(key addonhost.Key) bool {
		return key.InstallID == input.InstallID && (input.Version == "" || input.Version == key.Version) &&
			(input.PackageSha256 == "" || strings.EqualFold(input.PackageSha256, key.PackageSHA256))
	}
	var roots []string
	r.mu.Lock()
	for key, pending := range r.preparing {
		if matches(key) {
			pending.stopped = true
			pending.cancel()
		}
	}
	for key, pkg := range r.packages {
		if matches(key) {
			delete(r.packages, key)
			roots = append(roots, pkg.root)
		}
	}
	r.mu.Unlock()
	r.host.Stop(addonhost.Key{InstallID: input.InstallID, Version: input.Version, PackageSHA256: strings.ToLower(input.PackageSha256)})
	for _, root := range roots {
		_ = os.RemoveAll(root)
	}
	if input.Remove {
		_ = os.RemoveAll(filepath.Join(r.app.cfg.addonDir, "data", input.InstallID))
	}
	w.WriteHeader(http.StatusNoContent)
}

// RunPluginRunner starts the isolated HTTP process used for cloud plugins.
func RunPluginRunner() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	token, err := runnerToken(os.Getenv("KITE_ADDON_RUNNER_TOKEN_FILE"))
	if err != nil {
		return err
	}
	directory := os.Getenv("KITE_ADDON_DIR")
	if directory == "" {
		return errors.New("KITE_ADDON_DIR is required")
	}
	address := os.Getenv("KITE_ADDON_RUNNER_LISTEN")
	if address == "" {
		address = ":8790"
	}
	runner := newPluginRunner(token, directory)
	defer runner.host.Close()
	server := &http.Server{Addr: address, Handler: runner.routes(), ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout: 10 * time.Second, WriteTimeout: 75 * time.Second, IdleTimeout: 30 * time.Second}
	stopServer := context.AfterFunc(ctx, func() { _ = server.Close() })
	defer stopServer()
	if err := server.ListenAndServe(); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func runnerToken(name string) (string, error) {
	if name == "" {
		return "", errors.New("KITE_ADDON_RUNNER_TOKEN_FILE is required")
	}
	if file, err := os.Open(name); err == nil {
		defer file.Close()
		content, err := io.ReadAll(io.LimitReader(file, 4097))
		defer clear(content)
		token := strings.TrimSpace(string(content))
		if err == nil && len(content) <= 4096 && validMCPToken(token) {
			return token, nil
		}
	}
	return "", errors.New("unable to load the plugin runner token")
}

type addonRunnerClient struct {
	url, token string
	http       *http.Client
}

func (c *addonRunnerClient) post(ctx context.Context, path string, value, reply any) (bool, error) {
	body, err := json.Marshal(value)
	if err != nil {
		return false, err
	}
	defer clear(body)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url+path, bytes.NewReader(body))
	if err != nil {
		return false, err
	}
	req.GetBody = nil
	req.Header.Set("Authorization", "Bearer "+c.token)
	req.Header.Set("Content-Type", "application/json")
	connected := false
	req = req.WithContext(httptrace.WithClientTrace(req.Context(), &httptrace.ClientTrace{
		GotConn: func(httptrace.GotConnInfo) { connected = true },
	}))
	res, err := c.http.Do(req)
	if err != nil {
		return connected, err
	}
	defer res.Body.Close()
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return false, errors.New("plugin runner rejected the request")
	}
	if reply != nil {
		return true, json.NewDecoder(io.LimitReader(res.Body, 4<<20)).Decode(reply)
	}
	return true, nil
}

// errRunnerNotReached: the runner never took the call, unlike one it took and
// did not answer.
var errRunnerNotReached = errors.New("plugin runner not reached")

// healthy reports whether the runner answers its health check within a second.
func (c *addonRunnerClient) healthy(ctx context.Context) bool {
	_, ok := c.health(ctx)
	return ok
}

// health also returns the reply's headers, which declare what the runner can do.
func (c *addonRunnerClient) health(ctx context.Context) (http.Header, bool) {
	ctx, cancel := context.WithTimeout(ctx, time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+"/healthz", nil)
	if err != nil {
		return nil, false
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return nil, false
	}
	_ = res.Body.Close()
	return res.Header, res.StatusCode == http.StatusNoContent
}

// inventory reads what the runner holds, for reconciliation.
func (c *addonRunnerClient) inventory(ctx context.Context) (wire.AddonInventory, error) {
	var inv wire.AddonInventory
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, c.url+"/v1/inventory", nil)
	if err != nil {
		return inv, err
	}
	req.Header.Set("Authorization", "Bearer "+c.token)
	res, err := c.http.Do(req)
	if err != nil {
		return inv, err
	}
	defer res.Body.Close()
	if res.StatusCode != http.StatusOK {
		return inv, errors.New("plugin runner inventory unavailable")
	}
	return inv, json.NewDecoder(io.LimitReader(res.Body, 1<<20)).Decode(&inv)
}

func (a *App) startAddonRunner(ctx context.Context) {
	if !a.opsEnabled() || a.cfg.addonRunnerMode == "off" {
		return
	}
	mode := a.cfg.addonRunnerMode
	client := &addonRunnerClient{http: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}}}
	if mode == "url" {
		token, err := runnerToken(a.cfg.addonRunnerTokenFile)
		if err == nil && addonRunnerURL(a.cfg.addonRunnerURL) {
			client.url, client.token = strings.TrimRight(a.cfg.addonRunnerURL, "/"), token
			a.addonRunner.Store(client)
		}
		return
	}
	if mode != "child" || a.cfg.addonDir == "" {
		return
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return
	}
	address := listener.Addr().String()
	_ = listener.Close()
	binary, err := os.Executable()
	if err != nil {
		return
	}
	temporary, err := os.MkdirTemp("", "kite-addon-runner-")
	if err != nil {
		return
	}
	tokenFile := filepath.Join(temporary, "token")
	token := base64.RawURLEncoding.EncodeToString([]byte(uuid.NewString() + uuid.NewString()))
	if err := os.WriteFile(tokenFile, []byte(token), 0600); err != nil {
		_ = os.RemoveAll(temporary)
		return
	}
	life := ctx
	if a.runnerLife != nil {
		life = a.runnerLife
	}
	cmd := exec.CommandContext(life, binary, "plugin-runner")
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = 7 * time.Second
	cmd.Env = []string{"KITE_ADDON_DIR=" + a.cfg.addonDir, "KITE_ADDON_RUNNER_LISTEN=" + address,
		"KITE_ADDON_RUNNER_TOKEN_FILE=" + tokenFile, "PATH=" + os.Getenv("PATH"), "HOME=" + os.Getenv("HOME")}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(temporary)
		return
	}
	client.url, client.token = "http://"+address, token
	a.addonRunner.Store(client)
	go func() {
		_ = cmd.Wait()
		a.addonRunner.CompareAndSwap(client, nil)
		_ = os.RemoveAll(temporary)
	}()
}

func addonRunnerURL(raw string) bool {
	u, err := url.Parse(raw)
	if err != nil || u.Hostname() == "" || u.User != nil || u.RawQuery != "" || u.Fragment != "" ||
		(u.Path != "" && u.Path != "/") {
		return false
	}
	if u.Scheme == "https" {
		return true
	}
	if u.Scheme != "http" {
		return false
	}
	ip := net.ParseIP(u.Hostname())
	return ip != nil && ip.IsLoopback() || strings.EqualFold(u.Hostname(), "localhost")
}

func (a *App) addonRunnerRequest(ctx context.Context, install addonInstall, invoke *wire.AddonInvoke, credentials json.RawMessage,
	fetch *addonRunnerFetch) (addonRunnerResponse, error) {
	var reply addonRunnerResponse
	client := a.addonRunner.Load()
	if client == nil || install.Source != "official" {
		return reply, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
	}
	if !addonRunnerURL(client.url) {
		return reply, addonProblem{Code: "runner_insecure"}
	}
	prep, err := buildAddonPrepare(install, addonRunnerPlatform)
	if err != nil {
		return reply, err
	}
	if prep.PrepareID == "" {
		prep.PrepareID = invoke.ReqID
	}
	// Asked before every such call. A runner replaced after answering does not
	// know the field and gets no token it could read.
	if fetch != nil || invoke.File != nil {
		header, reached := client.health(ctx)
		switch {
		case !reached:
			return reply, addonProblem{Code: "plugin_unavailable", RetryAfterSec: 5}
		case fetch != nil && !runnerFetches(header):
			return reply, addonProblem{Code: "connect_host_update_required"}
		case invoke.File != nil && !runnerFiles(header):
			// compat: T-41 (scripts/guards/transitions.md)
			return reply, addonProblem{Code: "host_outdated"}
		}
	}
	req := addonRunnerRequest{Source: install.Source, Prepare: prep, Invoke: invoke, Credentials: credentials, FetchCredentials: fetch}
	sent, err := client.post(ctx, "/v1/run", req, &reply)
	if err != nil && !sent {
		err = fmt.Errorf("%w: %w", errRunnerNotReached, err)
	}
	return reply, err
}

func buildAddonPrepare(install addonInstall, platform string) (wire.AddonPrepare, error) {
	var artifacts []addon.Artifact
	if err := json.Unmarshal(install.ArtifactsJSON, &artifacts); err != nil {
		return wire.AddonPrepare{}, err
	}
	item, ok := addonArtifactFor(artifacts, platform)
	if !ok {
		return wire.AddonPrepare{}, addonProblem{Code: "plugin_package_mismatch"}
	}
	return wire.AddonPrepare{InstallID: install.ID, PrepareID: install.PrepareID.String, Name: install.Name, Version: install.Version,
		ManifestSHA256: strings.ToLower(install.ManifestSHA256),
		Artifact:       wire.AddonArtifact{URL: item.URL, SHA256: item.SHA256}, Signed: install.Source != "third_party"}, nil
}

func (a *App) prepareRunnerAddon(ctx context.Context, install addonInstall) (map[string]json.RawMessage, error) {
	client := a.addonRunner.Load()
	if client == nil || install.Source != "official" {
		return nil, addonProblem{Code: "runner_unavailable"}
	}
	if !addonRunnerURL(client.url) {
		return nil, addonProblem{Code: "runner_insecure"}
	}
	prep, err := buildAddonPrepare(install, addonRunnerPlatform)
	if err != nil {
		return nil, err
	}
	var reply addonRunnerPrepareResponse
	if _, err := client.post(ctx, "/v1/prepare", addonRunnerPrepareRequest{Source: install.Source, Prepare: prep}, &reply); err != nil {
		return nil, addonProblem{Code: "runner_unavailable"}
	}
	if reply.Ready != nil && reply.Failed == nil && reply.Ready.InstallID == prep.InstallID &&
		reply.Ready.PrepareID == prep.PrepareID && reply.Ready.Version == prep.Version &&
		strings.EqualFold(reply.Ready.PackageSha256, prep.Artifact.SHA256) {
		return reply.Ready.Tools, nil
	}
	if reply.Failed != nil && reply.Ready == nil && reply.Failed.InstallID == prep.InstallID &&
		reply.Failed.PrepareID == prep.PrepareID && reply.Failed.Version == prep.Version &&
		strings.EqualFold(reply.Failed.PackageSha256, prep.Artifact.SHA256) && reply.Failed.Code != "" {
		return nil, addonProblem{Code: addonHostPrepareCode(reply.Failed.Code), RetryAfterSec: reply.Failed.RetryAfterSec}
	}
	return nil, addonProblem{Code: "plugin_package_mismatch"}
}
