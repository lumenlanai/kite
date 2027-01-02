package daemon

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/wire"
)

type daemonAddonJob struct {
	prepare *wire.AddonPrepare
	pending *daemonAddonPreparation
	invoke  *wire.AddonInvoke
	pack    *wire.AddonPack
	view    *wire.AddonViewGet
	gen     uint64
	// deadline is when an invoke must have answered, from its budget on receipt.
	deadline time.Time
}

type daemonAddonPreparation struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	previous <-chan struct{}
}

type daemonAddonPackage struct {
	root           string
	specs          map[string]addonhost.Spec
	tools          map[string]json.RawMessage
	name           string
	manifestSHA256 string
}

type daemonAddonHost struct {
	host   *addonhost.Host
	ctx    context.Context
	dir    string
	seed   *secretmem.Buf
	public string
	// invokes has its own workers: a plugin that does not answer, or a slow
	// preparation, must not hold back another plugin's call.
	jobs      chan daemonAddonJob
	invokes   chan daemonAddonJob
	cancel    context.CancelFunc
	workers   sync.WaitGroup
	closeOnce sync.Once
	mu        sync.Mutex
	packages  map[addonhost.Key]daemonAddonPackage
	preparing map[addonhost.Key]*daemonAddonPreparation
	// dropped counts answers lost because the send buffer was full.
	dropped atomic.Uint64
}

// addonInventoryLimit caps each list in an addon.inventory frame.
const addonInventoryLimit = 1024

func (h *daemonAddonHost) close() {
	h.closeOnce.Do(func() {
		h.cancel()
		_ = h.host.Close()
		h.workers.Wait()
		h.seed.Free()
	})
}

func (l *RelayLink) initAddonHost() {
	if l.secretPool == nil || l.secretGuard == nil {
		return
	}
	base, err := os.UserCacheDir()
	if err != nil {
		return
	}
	seed, err := l.secretPool.Alloc(secretSeedLen)
	if err != nil {
		return
	}
	if _, err := rand.Read(seed.Bytes()); err != nil {
		seed.Free()
		return
	}
	private, err := hpke.DHKEM(ecdh.X25519()).NewPrivateKey(seed.Bytes())
	if err != nil {
		seed.Free()
		return
	}
	dir := filepath.Join(base, "kite-daemon", "plugins")
	// Nothing is prepared yet, so every unpacked package on disk is left over
	// from an earlier run.
	if err := os.RemoveAll(filepath.Join(dir, "packages")); err != nil {
		l.log.Warn("清理插件包目录失败", zap.Error(err))
	}
	if err := os.RemoveAll(filepath.Join(dir, "tmp")); err != nil {
		l.log.Warn("清理插件暂存目录失败", zap.Error(err))
	}
	ctx, cancel := context.WithCancel(l.ctx)
	h := &daemonAddonHost{host: addonhost.New(addonhost.Options{}), ctx: ctx, dir: dir,
		seed: seed, public: base64.StdEncoding.EncodeToString(private.PublicKey().Bytes()), jobs: make(chan daemonAddonJob, 64),
		invokes: make(chan daemonAddonJob, 64), cancel: cancel, packages: make(map[addonhost.Key]daemonAddonPackage), preparing: make(map[addonhost.Key]*daemonAddonPreparation)}
	l.addonHost = h
	for range 4 {
		h.workers.Go(func() { l.runAddonJobs(ctx, h, h.jobs) })
	}
	// Each call with credentials holds a few KB of the locked pool while it
	// runs; the small pool has no room for sixteen of them.
	callers := 16
	if l.lockedMemory.GuardBytes == smallGuardPoolBytes {
		callers = 4
	}
	for range callers {
		h.workers.Go(func() { l.runAddonJobs(ctx, h, h.invokes) })
	}
}

func (l *RelayLink) addonHostHello() *wire.AddonHostHello {
	if l.addonHost == nil {
		return nil
	}
	return &wire.AddonHostHello{Platform: runtime.GOOS + "-" + runtime.GOARCH, RecipientPK: l.addonHost.public}
}

func (l *RelayLink) handleAddonFrame(frame wire.Frame) {
	h := l.addonHost
	if h == nil {
		return
	}
	l.mu.Lock()
	gen := l.connectionGen
	l.mu.Unlock()
	job := daemonAddonJob{gen: gen}
	switch frame.Type {
	case wire.TypeAddonPrepare:
		var prepare wire.AddonPrepare
		if frame.Decode(&prepare) != nil || !addonCoordinate(prepare.InstallID) || !addonCoordinate(prepare.Version) ||
			prepare.PrepareID == "" || prepare.Name == "" || !addonhost.ValidManifestSHA256(prepare.ManifestSHA256) ||
			!validAddonDigest(prepare.Artifact.SHA256) {
			return
		}
		job.prepare = &prepare
		job.pending = h.registerPrepare(prepare)
	case wire.TypeAddonInvoke:
		var invoke wire.AddonInvoke
		if frame.Decode(&invoke) != nil || invoke.ReqID == "" || !addonCoordinate(invoke.InstallID) ||
			!addonCoordinate(invoke.Version) || !validAddonDigest(invoke.PackageSha256) || invoke.Server == "" || invoke.Tool == "" ||
			invoke.TimeoutMs < 1 || invoke.TimeoutMs > 45000 || invoke.BudgetMs < 1 || invoke.BudgetMs > 60000 {
			return
		}
		job.invoke = &invoke
		job.deadline = time.Now().Add(time.Duration(invoke.BudgetMs) * time.Millisecond)
	case wire.TypeAddonStop:
		var stop wire.AddonStop
		if frame.Decode(&stop) != nil || !addonCoordinate(stop.InstallID) || stop.Version != "" && !addonCoordinate(stop.Version) ||
			stop.PackageSha256 != "" && !validAddonDigest(stop.PackageSha256) {
			return
		}
		packages := h.stop(stop)
		if stop.Remove {
			go func() {
				for _, pkg := range packages {
					_ = os.RemoveAll(pkg.root)
				}
				_ = os.RemoveAll(filepath.Join(h.dir, "data", stop.InstallID))
			}()
		}
		return
	case wire.TypeAddonPack:
		var pack wire.AddonPack
		if frame.Decode(&pack) != nil || pack.ReqID == "" || pack.Path == "" || len(pack.Path) > 4096 {
			return
		}
		job.pack = &pack
	case wire.TypeAddonViewGet:
		var view wire.AddonViewGet
		if frame.Decode(&view) != nil || view.ReqID == "" || !validAddonDigest(view.PkgSha256) || !validAddonDigest(view.Sha256) ||
			!strings.HasPrefix(view.File, "com.lumenlan.kite/ui/") || !strings.HasSuffix(view.File, ".html") ||
			!filepath.IsLocal(view.File) {
			return
		}
		job.view = &view
	case wire.TypeAddonLocalKeep:
		var keep wire.AddonLocalKeep
		if frame.Decode(&keep) == nil && len(keep.Packages) <= 1024 {
			h.writeLocalKeep(keep)
		}
		return
	}
	queue := h.jobs
	if job.invoke != nil {
		queue = h.invokes
	}
	select {
	case queue <- job:
	default:
		switch {
		case job.prepare != nil:
			h.finishPrepare(*job.prepare, job.pending)
			l.replyAddonReady(gen, *job.prepare, nil, &addonhost.CallError{Code: "host_busy", RetryAfterSec: 1})
		case job.invoke != nil:
			l.replyAddonResult(gen, wire.AddonResult{ReqID: job.invoke.ReqID, Code: "plugin_unavailable", RetryAfterSec: 1})
		case job.pack != nil:
			l.replyAddonPacked(gen, wire.AddonPacked{ReqID: job.pack.ReqID, Code: "busy"})
		case job.view != nil:
			l.replyAddonView(gen, wire.AddonView{ReqID: job.view.ReqID, Code: "busy"})
		}
	}
}

func addonCoordinate(s string) bool {
	if s == "" || len(s) > 64 || s == "." || s == ".." || !filepath.IsLocal(s) || strings.ContainsAny(s, "/\\:\x00") {
		return false
	}
	return strings.TrimSpace(s) == s
}

func (l *RelayLink) runAddonJobs(ctx context.Context, h *daemonAddonHost, jobs <-chan daemonAddonJob) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-jobs:
			l.mu.Lock()
			current := job.gen == l.connectionGen && l.tunDone != nil
			l.mu.Unlock()
			if !current {
				if job.prepare != nil {
					h.finishPrepare(*job.prepare, job.pending)
				}
				continue
			}
			switch {
			case job.prepare != nil:
				l.runAddonPrepare(h, job)
			case job.invoke != nil:
				l.invokeAddonPackage(ctx, h, job.gen, *job.invoke, job.deadline)
			case job.pack != nil:
				l.runAddonPack(h, job.gen, *job.pack)
			case job.view != nil:
				l.runAddonView(h, job.gen, *job.view)
			}
		}
	}
}

func (h *daemonAddonHost) registerPrepare(prep wire.AddonPrepare) *daemonAddonPreparation {
	ctx, cancel := context.WithCancel(h.ctx)
	pending := &daemonAddonPreparation{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version, PackageSHA256: strings.ToLower(prep.Artifact.SHA256)}
	h.mu.Lock()
	defer h.mu.Unlock()
	if previous := h.preparing[key]; previous != nil {
		previous.cancel()
		pending.previous = previous.done
	}
	h.preparing[key] = pending
	return pending
}

func (h *daemonAddonHost) finishPrepare(prep wire.AddonPrepare, pending *daemonAddonPreparation) {
	pending.cancel()
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version, PackageSHA256: strings.ToLower(prep.Artifact.SHA256)}
	h.mu.Lock()
	if h.preparing[key] == pending {
		delete(h.preparing, key)
	}
	h.mu.Unlock()
	close(pending.done)
}

func (l *RelayLink) runAddonPrepare(h *daemonAddonHost, job daemonAddonJob) {
	prep, pending := *job.prepare, job.pending
	defer h.finishPrepare(prep, pending)
	if pending.previous != nil {
		select {
		case <-pending.previous:
		case <-pending.ctx.Done():
			return
		}
	}
	if pending.ctx.Err() != nil {
		return
	}
	tools, err := l.prepareAddonPackage(pending.ctx, h, prep)
	if pending.ctx.Err() == nil {
		l.replyAddonReady(job.gen, prep, tools, err)
	}
}

func (h *daemonAddonHost) stop(stop wire.AddonStop) []daemonAddonPackage {
	h.mu.Lock()
	defer h.mu.Unlock()
	var stopped []daemonAddonPackage
	for key, pending := range h.preparing {
		if key.InstallID == stop.InstallID && (stop.Version == "" || stop.Version == key.Version) &&
			(stop.PackageSha256 == "" || strings.EqualFold(stop.PackageSha256, key.PackageSHA256)) {
			pending.cancel()
		}
	}
	for key, pkg := range h.packages {
		if key.InstallID == stop.InstallID && (stop.Version == "" || stop.Version == key.Version) &&
			(stop.PackageSha256 == "" || strings.EqualFold(stop.PackageSha256, key.PackageSHA256)) {
			delete(h.packages, key)
			stopped = append(stopped, pkg)
		}
	}
	h.host.Stop(addonhost.Key{InstallID: stop.InstallID, Version: stop.Version, PackageSHA256: strings.ToLower(stop.PackageSha256)})
	return stopped
}

func (l *RelayLink) replyAddonReady(gen uint64, prep wire.AddonPrepare, tools map[string]json.RawMessage, resultErr error) {
	typ := wire.TypeAddonReady
	packageSha := strings.ToLower(prep.Artifact.SHA256)
	var result any = wire.AddonReady{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version,
		PackageSha256: packageSha, Tools: tools}
	if resultErr != nil {
		typ = wire.TypeAddonFailed
		failed := wire.AddonFailed{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version, PackageSha256: packageSha}
		failed.Code, failed.RetryAfterSec = addonhost.PrepareFailure(resultErr)
		result = failed
	}
	frame, err := wire.NewFrame(typ, result)
	if err == nil {
		l.sendAddonFrame(frame, gen, zap.String("installId", prep.InstallID))
	}
}

func (l *RelayLink) replyAddonResult(gen uint64, result wire.AddonResult) {
	frame, err := wire.NewFrame(wire.TypeAddonResult, result)
	if err == nil {
		l.sendAddonFrame(frame, gen, zap.String("reqId", result.ReqID))
	}
}

func (l *RelayLink) replyAddonPacked(gen uint64, packed wire.AddonPacked) {
	frame, err := wire.NewFrame(wire.TypeAddonPacked, packed)
	if err == nil {
		l.sendAddonFrame(frame, gen, zap.String("reqId", packed.ReqID))
	}
}

func (l *RelayLink) replyAddonView(gen uint64, view wire.AddonView) {
	frame, err := wire.NewFrame(wire.TypeAddonView, view)
	if err == nil {
		l.sendAddonFrame(frame, gen, zap.String("reqId", view.ReqID))
	}
}

// sendAddonFrame sends an addon answer on its connection generation. A frame
// lost to a full send buffer is not resent: the relay settles it by deadline
// and the next reconnect reconciles what this host holds.
func (l *RelayLink) sendAddonFrame(frame wire.Frame, gen uint64, subject zap.Field) {
	if l.enqueueOrdinaryJSONForGeneration(frame, gen, secretExitOrdinaryJSON).status != 2 {
		return
	}
	var dropped uint64
	if h := l.addonHost; h != nil {
		dropped = h.dropped.Add(1)
	}
	l.log.Warn("插件回包因发送缓冲已满被丢弃", zap.String("type", string(frame.Type)), subject, zap.Uint64("dropped", dropped))
}

// sendAddonInventory reports, once per accepted connection, which packages this
// host holds and which installs own a data directory, so the relay can resume
// or stop them.
func (l *RelayLink) sendAddonInventory(gen uint64) {
	h := l.addonHost
	if h == nil {
		return
	}
	frame, err := wire.NewFrame(wire.TypeAddonInventory, h.inventory())
	if err == nil {
		l.sendAddonFrame(frame, gen, zap.Skip())
	}
}

func (h *daemonAddonHost) inventory() wire.AddonInventory {
	inv := wire.AddonInventory{Held: []wire.AddonHeld{}, Data: []string{}}
	h.mu.Lock()
	for key := range h.packages {
		if len(inv.Held) == addonInventoryLimit {
			break
		}
		inv.Held = append(inv.Held, wire.AddonHeld{InstallID: key.InstallID, Version: key.Version, PackageSha256: key.PackageSHA256})
	}
	h.mu.Unlock()
	entries, _ := os.ReadDir(filepath.Join(h.dir, "data"))
	for _, entry := range entries {
		if len(inv.Data) == addonInventoryLimit {
			break
		}
		if entry.IsDir() && addonCoordinate(entry.Name()) {
			inv.Data = append(inv.Data, entry.Name())
		}
	}
	return inv
}

func (l *RelayLink) prepareAddonPackage(parent context.Context, h *daemonAddonHost, prep wire.AddonPrepare) (map[string]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version, PackageSHA256: strings.ToLower(prep.Artifact.SHA256)}
	h.mu.Lock()
	existing, ok := h.packages[key]
	h.mu.Unlock()
	manifestSHA256 := strings.ToLower(prep.ManifestSHA256)
	if ok && len(existing.tools) > 0 && existing.root != "" && existing.name == prep.Name && existing.manifestSHA256 == manifestSHA256 {
		if info, err := os.Stat(existing.root); err == nil && info.IsDir() {
			tools := make(map[string]json.RawMessage, len(existing.tools))
			for name, raw := range existing.tools {
				tools[name] = append(json.RawMessage(nil), raw...)
			}
			return tools, nil
		}
	}
	archive, err := l.fetchAddonPackage(ctx, prep)
	if err != nil {
		return nil, &addonhost.CallError{Code: "package_missing"}
	}
	data := filepath.Join(h.dir, "data", prep.InstallID)
	if err := os.MkdirAll(data, 0700); err != nil {
		return nil, &addonhost.CallError{Code: "host_storage_failed"}
	}
	root, err := addonhost.Unpack(ctx, archive, prep.Artifact.SHA256, filepath.Join(h.dir, "packages"))
	if err != nil {
		return nil, err
	}
	installed := false
	defer func() {
		if !installed {
			_ = os.RemoveAll(root)
		}
	}()
	specs, err := addonhost.PackageServers(root, data, prep.Name, prep.Version, prep.ManifestSHA256)
	if err != nil {
		return nil, &addonhost.CallError{Code: "plugin_package_mismatch"}
	}
	tools := make(map[string]json.RawMessage, len(specs))
	for server, spec := range specs {
		serverKey := key
		serverKey.Server = server
		list, err := h.host.Prepare(ctx, serverKey, spec)
		if err != nil {
			h.host.Stop(key)
			return nil, err
		}
		tools[server] = list
	}
	h.mu.Lock()
	if err := ctx.Err(); err != nil {
		h.host.Stop(key)
		h.mu.Unlock()
		return nil, err
	}
	old := h.packages[key]
	h.packages[key] = daemonAddonPackage{root: root, specs: specs, tools: tools, name: prep.Name, manifestSHA256: manifestSHA256}
	h.mu.Unlock()
	if old.root != "" {
		_ = os.RemoveAll(old.root)
	}
	installed = true
	return tools, nil
}

func (l *RelayLink) fetchAddonPackage(ctx context.Context, prep wire.AddonPrepare) ([]byte, error) {
	sha, err := hex.DecodeString(prep.Artifact.SHA256)
	if err != nil || len(sha) != 32 {
		return nil, errors.New("invalid plugin package digest")
	}
	if strings.HasPrefix(prep.Artifact.URL, "kite-local:") {
		root, err := os.OpenRoot(filepath.Join(l.addonHost.dir, "local"))
		if err != nil {
			return nil, errors.New("local plugin package unavailable")
		}
		defer root.Close()
		name := strings.ToLower(prep.Artifact.SHA256) + ".zip"
		info, err := root.Lstat(name)
		if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() || info.Size() > addonhost.PackageLimit {
			return nil, errors.New("local plugin package unavailable")
		}
		handle, err := root.Open(name)
		if err != nil {
			return nil, errors.New("local plugin package unavailable")
		}
		body, err := io.ReadAll(io.LimitReader(handle, addonhost.PackageLimit+1))
		_ = handle.Close()
		if err != nil || len(body) > addonhost.PackageLimit {
			return nil, errors.New("local plugin package unavailable")
		}
		sum := sha256.Sum256(body)
		if hex.EncodeToString(sum[:]) != strings.ToLower(prep.Artifact.SHA256) {
			return nil, errors.New("local plugin package digest mismatch")
		}
		return body, nil
	}
	address, client := prep.Artifact.URL, &http.Client{}
	if prep.Signed {
		address = strings.TrimRight(l.httpBase, "/") + "/v1/plugins/packages/" + prep.Artifact.SHA256
		*client = *l.http
		client.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	} else {
		dial := &net.Dialer{Timeout: 5 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
			host, _, err := net.SplitHostPort(address)
			if err != nil {
				return err
			}
			ip, err := netip.ParseAddr(host)
			if err != nil || !dialpolicy.AllowedUpstream(ip, false, nil) {
				return errors.New("plugin package address rejected")
			}
			return nil
		}}
		transport := &http.Transport{DialContext: dial.DialContext, TLSHandshakeTimeout: 5 * time.Second}
		defer transport.CloseIdleConnections()
		client.Transport = transport
		client.CheckRedirect = func(req *http.Request, via []*http.Request) error {
			if !addonPackageHTTPS(req.URL) || len(via) >= 10 {
				return errors.New("plugin package redirect rejected")
			}
			return nil
		}
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, address, nil)
	if err != nil || !prep.Signed && !addonPackageHTTPS(req.URL) {
		return nil, errors.New("invalid plugin package address")
	}
	if prep.Signed {
		req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
	}
	response, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer response.Body.Close()
	if response.StatusCode != http.StatusOK {
		return nil, errors.New("plugin package unavailable")
	}
	body, err := io.ReadAll(io.LimitReader(response.Body, addonhost.PackageLimit+1))
	if err != nil || len(body) > addonhost.PackageLimit {
		return nil, errors.New("plugin package exceeds its limit")
	}
	return body, nil
}

func addonPackageHTTPS(u *url.URL) bool {
	return u.Scheme == "https" && u.Hostname() != "" && u.User == nil && u.Fragment == "" && u.Opaque == ""
}

const addonFileMaxBytes = int64(50 << 20)

func injectAddonFileMeta(meta []byte, filePath, name string, size int64) ([]byte, error) {
	fields := map[string]json.RawMessage{}
	if len(meta) > 0 && string(meta) != "null" {
		if err := json.Unmarshal(meta, &fields); err != nil {
			return nil, err
		}
	}
	if fields == nil {
		fields = map[string]json.RawMessage{}
	}
	raw, err := json.Marshal(map[string]any{"path": filePath, "name": name, "size": size})
	if err != nil {
		return nil, err
	}
	fields[wire.AddonFileMetaKey] = raw
	return json.Marshal(fields)
}

func (l *RelayLink) writeAddonTemp(h *daemonAddonHost, r io.Reader, limit int64, digest string) (string, int64, error) {
	dir := filepath.Join(h.dir, "tmp")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return "", 0, err
	}
	tmp, err := os.CreateTemp(dir, ".file-*")
	if err != nil {
		return "", 0, err
	}
	path := tmp.Name()
	cleanup := func() {
		_ = tmp.Close()
		_ = os.Remove(path)
	}
	hash := sha256.New()
	size, err := io.Copy(io.MultiWriter(tmp, hash), io.LimitReader(r, limit+1))
	if err != nil || size > limit {
		cleanup()
		return "", 0, errors.New("addon file too large")
	}
	if digest != "" && !strings.EqualFold(hex.EncodeToString(hash.Sum(nil)), digest) {
		cleanup()
		return "", 0, errors.New("addon file digest mismatch")
	}
	if err := tmp.Chmod(0o400); err != nil {
		cleanup()
		return "", 0, err
	}
	if err := tmp.Close(); err != nil {
		_ = os.Remove(path)
		return "", 0, err
	}
	return path, size, nil
}

func daemonValidAddonDigest(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}

func daemonSameOrigin(base string, target *url.URL) bool {
	parsed, err := url.Parse(base)
	if err != nil || !parsed.IsAbs() || parsed.Host == "" || target == nil {
		return false
	}
	return strings.EqualFold(parsed.Scheme, target.Scheme) && strings.EqualFold(parsed.Host, target.Host)
}

func (l *RelayLink) stageDaemonAddonFile(ctx context.Context, h *daemonAddonHost, invoke wire.AddonInvoke, baseMeta []byte) ([]byte, int64, func(), error) {
	noop := func() {}
	f := invoke.File
	if f == nil {
		return baseMeta, 0, noop, nil
	}
	if f.MaxBytes <= 0 || f.MaxBytes > addonFileMaxBytes {
		return nil, 0, noop, errors.New("invalid file limit")
	}
	limit := min(f.MaxBytes, addonFileMaxBytes)
	var filePath string
	var size int64
	var cleanup func()
	switch {
	case f.Root != "" || f.RelPath != "":
		abs, err := resolveInWorkspaceWithPolicy(f.Root, f.RelPath, f.WorkspacePolicy)
		if err != nil {
			return nil, 0, noop, err
		}
		source, err := os.Open(abs)
		if err != nil {
			return nil, 0, noop, err
		}
		defer source.Close()
		fi, err := source.Stat()
		if err != nil || !fi.Mode().IsRegular() || fi.Size() < 0 || fi.Size() > limit {
			return nil, 0, noop, errors.New("invalid addon source file")
		}
		filePath, size, err = l.writeAddonTemp(h, source, limit, f.SHA256)
		if err != nil {
			return nil, 0, noop, err
		}
		cleanup = func() { _ = os.Remove(filePath) }
	case f.GetURL != "":
		if !daemonValidAddonDigest(f.SHA256) {
			return nil, 0, noop, errors.New("missing addon file digest")
		}
		if f.Size < 0 || f.Size > limit {
			return nil, 0, noop, errors.New("invalid addon file size")
		}
		target, err := url.Parse(f.GetURL)
		if err != nil {
			return nil, 0, noop, errors.New("invalid addon file address")
		}
		if !target.IsAbs() {
			base, berr := url.Parse(l.httpBase)
			if berr != nil || !base.IsAbs() {
				return nil, 0, noop, errors.New("invalid addon file address")
			}
			target = base.ResolveReference(target)
		}
		if target.Scheme != "https" && target.Scheme != "http" {
			return nil, 0, noop, errors.New("invalid addon file address")
		}
		sameOrigin := daemonSameOrigin(l.httpBase, target)
		handoffPath := strings.HasPrefix(target.Path, "/v1/addon-files/") &&
			strings.TrimPrefix(target.Path, "/v1/addon-files/") != "" &&
			!strings.Contains(strings.TrimPrefix(target.Path, "/v1/addon-files/"), "/")
		var clientTransport http.RoundTripper
		if sameOrigin {
			clientTransport = l.xferClient().Transport
			if clientTransport == nil {
				clientTransport = http.DefaultTransport
			}
		} else {
			if target.Scheme != "https" {
				return nil, 0, noop, errors.New("addon file address requires https")
			}
			dialer := &net.Dialer{Timeout: 10 * time.Second, Control: func(_, address string, _ syscall.RawConn) error {
				host, _, err := net.SplitHostPort(address)
				if err != nil {
					return err
				}
				ip, err := netip.ParseAddr(host)
				if err != nil || !dialpolicy.AllowedUpstream(ip, false, nil) {
					return errors.New("addon file address rejected")
				}
				return nil
			}}
			transport := &http.Transport{DialContext: dialer.DialContext, TLSHandshakeTimeout: 10 * time.Second}
			defer transport.CloseIdleConnections()
			clientTransport = transport
		}
		var cancel context.CancelFunc
		ctx, cancel = context.WithTimeout(ctx, 30*time.Second)
		defer cancel()
		req, err := http.NewRequestWithContext(ctx, http.MethodGet, target.String(), nil)
		if err != nil {
			return nil, 0, noop, errors.New("invalid addon file address")
		}
		if sameOrigin && handoffPath {
			if l.cfg != nil && l.cfg.Token != "" {
				req.Header.Set("Authorization", "Bearer "+l.cfg.Token)
			}
			req.Header.Set("X-Kite-Install-Id", invoke.InstallID)
			req.Header.Set("X-Kite-Call-Id", invoke.ReqID)
		}
		client := &http.Client{Transport: clientTransport, CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}}
		res, err := client.Do(req)
		if err != nil {
			return nil, 0, noop, err
		}
		defer res.Body.Close()
		if res.StatusCode != http.StatusOK || res.ContentLength > limit || res.ContentLength >= 0 && res.ContentLength != f.Size {
			return nil, 0, noop, errors.New("addon file download failed")
		}
		filePath, size, err = l.writeAddonTemp(h, res.Body, limit, f.SHA256)
		if err != nil {
			return nil, 0, noop, err
		}
		if size != f.Size {
			_ = os.Remove(filePath)
			return nil, 0, noop, errors.New("addon file size mismatch")
		}
		cleanup = func() { _ = os.Remove(filePath) }
	default:
		return nil, 0, noop, errors.New("missing addon file source")
	}
	meta, err := injectAddonFileMeta(baseMeta, filePath, f.Name, size)
	if err != nil {
		cleanup()
		return nil, 0, noop, err
	}
	return meta, size, cleanup, nil
}

func (l *RelayLink) invokeAddonPackage(ctx context.Context, h *daemonAddonHost, gen uint64, invoke wire.AddonInvoke, deadline time.Time) {
	result := wire.AddonResult{ReqID: invoke.ReqID}
	timeout := time.Duration(invoke.TimeoutMs) * time.Millisecond
	// Start only a call that can finish before the relay settles it; one that
	// waited too long in the queue is answered without running.
	if time.Until(deadline) < timeout {
		result.Code, result.RetryAfterSec = "plugin_unavailable", 1
		l.replyAddonResult(gen, result)
		return
	}
	key := addonhost.Key{InstallID: invoke.InstallID, Version: invoke.Version, PackageSHA256: strings.ToLower(invoke.PackageSha256)}
	h.mu.Lock()
	pkg := h.packages[key]
	spec, found := pkg.specs[invoke.Server]
	h.mu.Unlock()
	if !found {
		result.Code = "package_missing"
		l.replyAddonResult(gen, result)
		return
	}
	// A frame carries either delivered credentials or a token for the host.
	if invoke.Fetch != nil && invoke.SealedCredentials != nil {
		result.Code = "mcp_input_invalid"
		l.replyAddonResult(gen, result)
		return
	}
	meta, secrets, release, err := l.addonInvocationMeta(h, invoke)
	if err != nil {
		result.Code, result.RetryAfterSec = "plugin_unavailable", 1
		l.replyAddonResult(gen, result)
		return
	}
	defer release()
	fileMeta, fileSize, cleanupFile, fileErr := l.stageDaemonAddonFile(ctx, h, invoke, meta)
	if fileErr != nil {
		result.Code = "mcp_input_invalid"
		l.replyAddonResult(gen, result)
		return
	}
	meta = fileMeta
	if invoke.File != nil {
		defer clear(fileMeta)
	}
	defer cleanupFile()
	if invoke.File != nil {
		result.FileSize = fileSize
	}
	var fetch *addonhost.Fetch
	if invoke.Fetch != nil {
		var drop func()
		if fetch, drop, err = l.openAddonFetch(h, invoke); err != nil {
			result.Code, result.RetryAfterSec = "plugin_unavailable", 1
			l.replyAddonResult(gen, result)
			return
		}
		defer drop()
	}
	key.Server = invoke.Server
	result.Result, err = h.host.Call(ctx, key, spec, addonhost.Request{
		Tool: invoke.Tool, Arguments: invoke.Arguments, Meta: meta, Timeout: timeout, Secrets: secrets, Fetch: fetch,
	})
	result.CredentialRejected = fetch != nil && fetch.Rejected()
	if err != nil {
		var callErr *addonhost.CallError
		switch {
		case errors.As(err, &callErr) && callErr.Dispatched:
			result.Code = "ops_outcome_unknown"
		case errors.As(err, &callErr):
			result.Code, result.RetryAfterSec = callErr.Code, callErr.RetryAfterSec
		default:
			result.Code, result.RetryAfterSec = "plugin_unavailable", 1
		}
	}
	l.replyAddonResult(gen, result)
}

const addonCredentialsMeta = "com.lumenlan.kite/credentials"

// addonInvocationMeta opens the sealed secret credentials and merges them with
// the plain fields the relay sent in meta, so the plugin sees one object. Only
// opened secret values of at least secretguard.MinVariantLen bytes are
// registered for masking; the returned secrets feed stderr masking and are
// cleared by release.
func (l *RelayLink) addonInvocationMeta(h *daemonAddonHost, invoke wire.AddonInvoke) ([]byte, [][]byte, func(), error) {
	if invoke.SealedCredentials == nil {
		return invoke.Meta, nil, func() {}, nil
	}
	var meta map[string]json.RawMessage
	if len(invoke.Meta) != 0 && json.Unmarshal(invoke.Meta, &meta) != nil {
		return nil, nil, nil, errors.New("invalid plugin metadata")
	}
	// An unset wire.AddonInvoke.Meta is encoded as JSON null.
	if meta == nil {
		meta = make(map[string]json.RawMessage)
	}
	credentials := make(map[string]json.RawMessage)
	if raw := meta[addonCredentialsMeta]; len(raw) != 0 && string(raw) != "null" {
		if json.Unmarshal(raw, &credentials) != nil {
			return nil, nil, nil, errors.New("invalid plugin metadata")
		}
	}
	locked, err := l.openAddonSealed(h, invoke, *invoke.SealedCredentials, "kite-addon-cred/v1")
	if err != nil {
		return nil, nil, nil, err
	}
	defer locked.Free()
	var values map[string]json.RawMessage
	if json.Unmarshal(locked.Bytes(), &values) != nil || values == nil {
		return nil, nil, nil, errors.New("invalid plugin credentials")
	}
	defer func() {
		for _, value := range values {
			clear(value)
		}
	}()
	var guards []string
	var secrets [][]byte
	drop := func() {
		for _, id := range guards {
			l.secretGuard.DropValue(id)
		}
		for _, value := range secrets {
			clear(value)
		}
	}
	for key, raw := range values {
		value, ok := addonhost.JSONString(raw)
		if !ok {
			drop()
			return nil, nil, nil, errors.New("invalid plugin credentials")
		}
		secrets = append(secrets, value)
		credentials[key] = raw
		if len(value) < secretguard.MinVariantLen {
			continue
		}
		id := invoke.ReqID + "|" + strconv.Itoa(len(guards))
		if _, err := l.secretGuard.Add(invoke.InstallID, id, value); err != nil {
			drop()
			return nil, nil, nil, err
		}
		guards = append(guards, id)
	}
	merged, err := json.Marshal(credentials)
	if err != nil {
		drop()
		return nil, nil, nil, err
	}
	meta[addonCredentialsMeta] = merged
	body, err := json.Marshal(meta)
	clear(merged)
	if err != nil {
		drop()
		return nil, nil, nil, err
	}
	return body, secrets, func() {
		clear(body)
		drop()
	}, nil
}

// openAddonSealed opens an envelope the relay sealed for this call and purpose
// into locked memory, which the caller frees.
func (l *RelayLink) openAddonSealed(h *daemonAddonHost, invoke wire.AddonInvoke, sealed wire.AddonSealedCredentials, purpose string) (*secretmem.Buf, error) {
	if sealed.Suite != secrethpke.SuiteID {
		return nil, errors.New("plugin credential suite mismatch")
	}
	enc, encErr := base64.StdEncoding.DecodeString(sealed.Enc)
	ct, ctErr := base64.StdEncoding.DecodeString(sealed.Ct)
	if encErr != nil || ctErr != nil {
		return nil, errors.New("invalid plugin credential envelope")
	}
	aad := []byte(invoke.ReqID + "|" + invoke.InstallID + "|" + l.bootID)
	cleartext, err := secrethpke.Open(h.seed.Bytes(), enc, ct, []byte(purpose), aad)
	if err != nil {
		return nil, err
	}
	defer clear(cleartext)
	return l.secretPool.Copy(cleartext)
}

// openAddonFetch opens the token the host keeps for a call's own requests. It is
// masked in everything leaving this process until release.
func (l *RelayLink) openAddonFetch(h *daemonAddonHost, invoke wire.AddonInvoke) (*addonhost.Fetch, func(), error) {
	grant := invoke.Fetch
	token, err := l.openAddonSealed(h, invoke, grant.Sealed, wire.AddonFetchSealInfo)
	if err != nil {
		return nil, nil, err
	}
	release := token.Free
	if len(token.Bytes()) >= secretguard.MinVariantLen {
		id := invoke.ReqID + "|fetch"
		if _, err := l.secretGuard.Add(invoke.InstallID, id, token.Bytes()); err != nil {
			token.Free()
			return nil, nil, err
		}
		release = func() {
			l.secretGuard.DropValue(id)
			token.Free()
		}
	}
	return &addonhost.Fetch{Hosts: grant.Hosts, Header: grant.Header, Prefix: grant.Prefix, Token: token.Bytes()}, release, nil
}
