package daemon

import (
	"context"
	"crypto/ecdh"
	"crypto/hpke"
	"crypto/rand"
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
	"syscall"
	"time"

	"github.com/lumenlanai/kite/kit/addonhost"
	"github.com/lumenlanai/kite/kit/secretmem"
	"github.com/lumenlanai/kite/lib/dialpolicy"
	"github.com/lumenlanai/kite/lib/secrethpke"
	"github.com/lumenlanai/kite/wire"
)

type daemonAddonJob struct {
	prepare *wire.AddonPrepare
	pending *daemonAddonPreparation
	invoke  *wire.AddonInvoke
	gen     uint64
}

type daemonAddonPreparation struct {
	ctx      context.Context
	cancel   context.CancelFunc
	done     chan struct{}
	previous <-chan struct{}
}

type daemonAddonPackage struct {
	root  string
	specs map[string]addonhost.Spec
}

type daemonAddonHost struct {
	host      *addonhost.Host
	ctx       context.Context
	dir       string
	seed      *secretmem.Buf
	public    string
	jobs      chan daemonAddonJob
	cancel    context.CancelFunc
	workers   sync.WaitGroup
	closeOnce sync.Once
	mu        sync.Mutex
	packages  map[addonhost.Key]daemonAddonPackage
	preparing map[addonhost.Key]*daemonAddonPreparation
}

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
	ctx, cancel := context.WithCancel(l.ctx)
	h := &daemonAddonHost{host: addonhost.New(addonhost.Options{}), ctx: ctx, dir: filepath.Join(base, "kite-daemon", "plugins"),
		seed: seed, public: base64.StdEncoding.EncodeToString(private.PublicKey().Bytes()), jobs: make(chan daemonAddonJob, 64),
		cancel: cancel, packages: make(map[addonhost.Key]daemonAddonPackage), preparing: make(map[addonhost.Key]*daemonAddonPreparation)}
	l.addonHost = h
	for range 4 {
		h.workers.Go(func() { l.runAddonJobs(ctx, h) })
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
			prepare.PrepareID == "" || prepare.Name == "" || !addonhost.ValidManifestSHA256(prepare.ManifestSHA256) {
			return
		}
		job.prepare = &prepare
		job.pending = h.registerPrepare(prepare)
	case wire.TypeAddonInvoke:
		var invoke wire.AddonInvoke
		if frame.Decode(&invoke) != nil || invoke.ReqID == "" || !addonCoordinate(invoke.InstallID) ||
			!addonCoordinate(invoke.Version) || invoke.Server == "" || invoke.Tool == "" || invoke.TimeoutMs < 1 || invoke.TimeoutMs > 45000 {
			return
		}
		job.invoke = &invoke
	case wire.TypeAddonStop:
		var stop wire.AddonStop
		if frame.Decode(&stop) != nil || !addonCoordinate(stop.InstallID) || stop.Version != "" && !addonCoordinate(stop.Version) {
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
	}
	select {
	case h.jobs <- job:
	default:
		switch {
		case job.prepare != nil:
			h.finishPrepare(*job.prepare, job.pending)
			l.replyAddonReady(gen, *job.prepare, nil, &addonhost.CallError{Code: "plugin_unavailable", RetryAfterSec: 1})
		case job.invoke != nil:
			l.replyAddonResult(gen, wire.AddonResult{ReqID: job.invoke.ReqID, Code: "plugin_unavailable", RetryAfterSec: 1})
		}
	}
}

func addonCoordinate(s string) bool {
	if s == "" || len(s) > 64 || s == "." || s == ".." || !filepath.IsLocal(s) || strings.ContainsAny(s, "/\\:\x00") {
		return false
	}
	return strings.TrimSpace(s) == s
}

func (l *RelayLink) runAddonJobs(ctx context.Context, h *daemonAddonHost) {
	for {
		select {
		case <-ctx.Done():
			return
		case job := <-h.jobs:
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
				l.invokeAddonPackage(ctx, h, job.gen, *job.invoke)
			}
		}
	}
}

func (h *daemonAddonHost) registerPrepare(prep wire.AddonPrepare) *daemonAddonPreparation {
	ctx, cancel := context.WithCancel(h.ctx)
	pending := &daemonAddonPreparation{ctx: ctx, cancel: cancel, done: make(chan struct{})}
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version}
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
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version}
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
		if key.InstallID == stop.InstallID && (stop.Version == "" || stop.Version == key.Version) {
			pending.cancel()
		}
	}
	for key, pkg := range h.packages {
		if key.InstallID == stop.InstallID && (stop.Version == "" || stop.Version == key.Version) {
			delete(h.packages, key)
			stopped = append(stopped, pkg)
		}
	}
	h.host.Stop(addonhost.Key{InstallID: stop.InstallID, Version: stop.Version})
	return stopped
}

func (l *RelayLink) replyAddonReady(gen uint64, prep wire.AddonPrepare, tools map[string]json.RawMessage, resultErr error) {
	typ := wire.TypeAddonReady
	var result any = wire.AddonReady{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version, Tools: tools}
	if resultErr != nil {
		typ = wire.TypeAddonFailed
		failed := wire.AddonFailed{InstallID: prep.InstallID, PrepareID: prep.PrepareID, Version: prep.Version, Code: "plugin_unavailable", RetryAfterSec: 1}
		var hostErr *addonhost.CallError
		if errors.As(resultErr, &hostErr) {
			failed.Code, failed.RetryAfterSec = hostErr.Code, hostErr.RetryAfterSec
		}
		result = failed
	}
	frame, err := wire.NewFrame(typ, result)
	if err == nil {
		l.enqueueOrdinaryJSONForGeneration(frame, gen)
	}
}

func (l *RelayLink) replyAddonResult(gen uint64, result wire.AddonResult) {
	frame, err := wire.NewFrame(wire.TypeAddonResult, result)
	if err == nil {
		l.enqueueOrdinaryJSONForGeneration(frame, gen)
	}
}

func (l *RelayLink) prepareAddonPackage(parent context.Context, h *daemonAddonHost, prep wire.AddonPrepare) (map[string]json.RawMessage, error) {
	ctx, cancel := context.WithTimeout(parent, time.Minute)
	defer cancel()
	archive, err := l.fetchAddonPackage(ctx, prep)
	if err != nil {
		return nil, &addonhost.CallError{Code: "package_missing"}
	}
	data := filepath.Join(h.dir, "data", prep.InstallID)
	if err := os.MkdirAll(data, 0700); err != nil {
		return nil, err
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
	if err != nil || len(specs) == 0 {
		return nil, &addonhost.CallError{Code: "plugin_package_mismatch"}
	}
	key := addonhost.Key{InstallID: prep.InstallID, Version: prep.Version}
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
	h.packages[key] = daemonAddonPackage{root: root, specs: specs}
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

func (l *RelayLink) invokeAddonPackage(ctx context.Context, h *daemonAddonHost, gen uint64, invoke wire.AddonInvoke) {
	result := wire.AddonResult{ReqID: invoke.ReqID}
	key := addonhost.Key{InstallID: invoke.InstallID, Version: invoke.Version}
	h.mu.Lock()
	pkg := h.packages[key]
	spec, found := pkg.specs[invoke.Server]
	h.mu.Unlock()
	if !found {
		result.Code = "package_missing"
		l.replyAddonResult(gen, result)
		return
	}
	meta, release, err := l.addonInvocationMeta(h, invoke)
	if err != nil {
		result.Code, result.RetryAfterSec = "plugin_unavailable", 1
		l.replyAddonResult(gen, result)
		return
	}
	defer release()
	key.Server = invoke.Server
	result.Result, err = h.host.Call(ctx, key, spec, addonhost.Request{
		Tool: invoke.Tool, Arguments: invoke.Arguments, Meta: meta, Timeout: time.Duration(invoke.TimeoutMs) * time.Millisecond,
	})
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

func (l *RelayLink) addonInvocationMeta(h *daemonAddonHost, invoke wire.AddonInvoke) ([]byte, func(), error) {
	if invoke.SealedCredentials == nil {
		return invoke.Meta, func() {}, nil
	}
	sealed := invoke.SealedCredentials
	if sealed.Suite != secrethpke.SuiteID {
		return nil, nil, errors.New("plugin credential suite mismatch")
	}
	enc, encErr := base64.StdEncoding.DecodeString(sealed.Enc)
	ct, ctErr := base64.StdEncoding.DecodeString(sealed.Ct)
	if encErr != nil || ctErr != nil {
		return nil, nil, errors.New("invalid plugin credential envelope")
	}
	aad := []byte(invoke.ReqID + "|" + invoke.InstallID + "|" + l.bootID)
	cleartext, err := secrethpke.Open(h.seed.Bytes(), enc, ct, []byte("kite-addon-cred/v1"), aad)
	if err != nil {
		return nil, nil, err
	}
	locked, err := l.secretPool.Copy(cleartext)
	clear(cleartext)
	if err != nil {
		return nil, nil, err
	}
	defer locked.Free()
	var values map[string]json.RawMessage
	if json.Unmarshal(locked.Bytes(), &values) != nil || values == nil {
		return nil, nil, errors.New("invalid plugin credentials")
	}
	defer func() {
		for _, value := range values {
			clear(value)
		}
	}()
	var guards []string
	drop := func() {
		for _, id := range guards {
			l.secretGuard.DropValue(id)
		}
	}
	for _, raw := range values {
		var text string
		if err := json.Unmarshal(raw, &text); err != nil {
			drop()
			return nil, nil, err
		}
		id := invoke.ReqID + "|" + strconv.Itoa(len(guards))
		value := []byte(text)
		_, err = l.secretGuard.Add(invoke.InstallID, id, value)
		clear(value)
		if err != nil {
			drop()
			return nil, nil, err
		}
		guards = append(guards, id)
	}
	var meta map[string]json.RawMessage
	if len(invoke.Meta) != 0 && json.Unmarshal(invoke.Meta, &meta) != nil {
		drop()
		return nil, nil, errors.New("invalid plugin metadata")
	}
	// An unset wire.AddonInvoke.Meta is encoded as JSON null.
	if meta == nil {
		meta = make(map[string]json.RawMessage)
	}
	meta["com.lumenlan.kite/credentials"] = locked.Bytes()
	body, err := json.Marshal(meta)
	if err != nil {
		drop()
		return nil, nil, err
	}
	return body, func() {
		clear(body)
		drop()
	}, nil
}
