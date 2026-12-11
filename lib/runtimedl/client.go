package runtimedl

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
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
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/lumenlanai/kite/internal/updatedownload"
)

// Error carries stable reason codes and audit context; consumers supply all UI text.
type Error struct {
	Reason   string
	Source   string
	File     string
	Received int64
	Err      error
}

func (e *Error) Error() string { return fmt.Sprintf("%s: %s: %v", e.Reason, e.File, e.Err) }
func (e *Error) Unwrap() error { return e.Err }

type timer interface{ Stop() bool }
type clock struct {
	now   func() time.Time
	after func(time.Duration, func()) timer
}
type client struct {
	opts  Options
	base  *url.URL
	http  *http.Client
	clock clock
	nodes *nodeDialer
	mu    sync.Mutex
	// Narrow filesystem seams for deterministic ENOSPC tests; never supplied by relay.
	open  func(string, int, os.FileMode) (*os.File, error)
	write func(*os.File, []byte) (int, error)
}

var errIdle = errors.New("runtime download idle timeout")
var errConnect = errors.New("runtime connection timeout")
var errTLS = errors.New("runtime TLS handshake timeout")
var errHeaders = errors.New("runtime response header timeout")
var errTotal = errors.New("runtime download total timeout")
var errDigest = errors.New("runtime artifact digest mismatch")

// New implements the N0 frozen construction contract. Only the compiled lock
// supplies Source and Artifact; no environment variable changes either one.
func New(opts Options) (Client, error) {
	base, err := url.Parse(opts.Source)
	if err != nil || base.Scheme != "https" || base.Host == "" || base.User != nil || base.RawQuery != "" || base.Fragment != "" || !strings.HasSuffix(base.Path, "/") {
		return nil, errors.New("runtime source must be an absolute HTTPS directory")
	}
	if opts.DownloadDir == "" || opts.AttemptStateDir == "" {
		return nil, errors.New("runtime download directories required")
	}
	allowed := map[string]bool{strings.ToLower(base.Hostname()): true}
	for _, host := range opts.AllowedHosts {
		host = strings.ToLower(strings.TrimSpace(host))
		if host == "" || strings.ContainsAny(host, "/@: ") {
			return nil, errors.New("runtime allowed host must be a bare hostname")
		}
		allowed[host] = true
	}
	if opts.Now == nil {
		opts.Now = time.Now
	}
	var c *client
	tr := &http.Transport{
		Proxy: opts.Proxy,
		DialContext: func(ctx context.Context, network, addr string) (net.Conn, error) {
			return c.nodes.DialContext(ctx, network, addr)
		},
		TLSHandshakeTimeout:   15 * time.Second,
		ResponseHeaderTimeout: 30 * time.Second,
		DisableCompression:    true,
	}
	if opts.RootCAs != nil {
		tr.TLSClientConfig = &tls.Config{RootCAs: opts.RootCAs, MinVersion: tls.VersionTLS12}
	}
	if tr.Proxy == nil {
		tr.Proxy = http.ProxyFromEnvironment
	}
	// poll-ok: 收到字节是主信号；可注入计时器只用于 60 秒无字节和 4 小时截止。
	c = &client{opts: opts, base: base, nodes: newNodeDialer(opts.Now), clock: clock{now: opts.Now, after: func(d time.Duration, f func()) timer { return time.AfterFunc(d, f) }}, open: os.OpenFile, write: func(f *os.File, b []byte) (int, error) { return f.Write(b) }}
	c.http = &http.Client{Transport: tr, CheckRedirect: func(req *http.Request, via []*http.Request) error {
		if len(via) >= 10 || req.URL.Scheme != "https" || req.URL.User != nil || !allowed[strings.ToLower(req.URL.Hostname())] {
			return errors.New("runtime redirect outside HTTPS source host")
		}
		req.Header.Del("Referer")
		return nil
	}}
	return c, nil
}

func (c *client) Reset(digest string) error {
	if err := validDigest(digest); err != nil {
		return err
	}
	return updatedownload.Reset(c.opts.AttemptStateDir, strings.ToLower(digest))
}
func (c *client) NextRetry(digest string) (time.Time, error) {
	if err := validDigest(digest); err != nil {
		return time.Time{}, err
	}
	return updatedownload.NextRetry(c.opts.AttemptStateDir, strings.ToLower(digest), c.clock.now())
}
func validDigest(digest string) error {
	b, err := hex.DecodeString(digest)
	if err != nil || len(b) != sha256.Size {
		return errors.New("invalid runtime SHA256")
	}
	return nil
}
func integrityBytes(value string) ([]byte, error) {
	if !strings.HasPrefix(value, "sha512-") {
		return nil, errors.New("invalid runtime integrity")
	}
	b, err := base64.StdEncoding.Strict().DecodeString(strings.TrimPrefix(value, "sha512-"))
	if err != nil || len(b) != sha512.Size {
		return nil, errors.New("invalid runtime integrity")
	}
	return b, nil
}
func artifactKey(a Artifact) string {
	if a.SHA256 != "" {
		return strings.ToLower(a.SHA256)
	}
	h := sha256.Sum256([]byte(a.Integrity))
	return hex.EncodeToString(h[:])
}
func (c *client) artifactURL(a Artifact) (string, error) {
	if a.SHA256 == "" && a.Integrity == "" {
		return "", errors.New("missing runtime artifact digest")
	}
	if a.SHA256 != "" {
		if err := validDigest(a.SHA256); err != nil {
			return "", err
		}
	}
	if a.Integrity != "" {
		if _, err := integrityBytes(a.Integrity); err != nil {
			return "", err
		}
	}
	if a.Size < 0 {
		return "", errors.New("invalid runtime artifact size")
	}
	// Reject escaped separators, dot paths, authorities, query and fragment. Concatenation
	// is deliberate: ResolveReference would allow an artifact to replace the authority.
	if a.Path == "" || strings.ContainsAny(a.Path, "\\:%?#\x00") || strings.HasPrefix(a.Path, "/") {
		return "", errors.New("invalid runtime artifact path")
	}
	for _, p := range strings.Split(a.Path, "/") {
		if p == "" || p == "." || p == ".." {
			return "", errors.New("invalid runtime artifact path")
		}
	}
	return c.opts.Source + a.Path, nil
}
func (c *client) failure(reason string, a Artifact, received int64, err error) error {
	if errors.Is(err, syscall.ENOSPC) {
		reason = "disk_space"
	}
	return &Error{Reason: reason, Source: c.opts.Source, File: a.Path, Received: received, Err: err}
}

func (c *client) Download(ctx context.Context, a Artifact) (string, error) {
	return c.download(ctx, a, true)
}

func (c *client) download(ctx context.Context, a Artifact, device bool) (string, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	target, err := c.artifactURL(a)
	if err != nil {
		return "", c.failure("download_failed", a, 0, err)
	}
	a.SHA256 = strings.ToLower(a.SHA256)
	key := artifactKey(a)
	if err := os.MkdirAll(c.opts.DownloadDir, 0700); err != nil {
		return "", c.failure("download_failed", a, 0, err)
	}
	if err := os.MkdirAll(c.opts.AttemptStateDir, 0700); err != nil {
		return "", c.failure("download_failed", a, 0, err)
	}
	part := filepath.Join(c.opts.DownloadDir, key+".part")
	if ok, err := verify(part, a); err != nil {
		return "", c.failure("download_failed", a, 0, err)
	} else if ok {
		if a.Size == 0 {
			c.progress(0, 0)
		} else {
			c.progress(a.Size, a.Size)
		}
		return part, nil
	}
	at := c.clock.now()
	if device {
		if err := updatedownload.Reserve(c.opts.AttemptStateDir, key, at); err != nil {
			return "", c.failure("download_failed", a, 0, err)
		}
	}
	ctx, cancel := context.WithCancelCause(ctx)
	defer cancel(nil)
	total := c.clock.after(4*time.Hour, func() { cancel(errTotal) })
	defer total.Stop()
	var totalReceived int64
	if a.Size == 0 && c.opts.OnProgress != nil {
		original := c.opts.OnProgress
		defer func() { c.opts.OnProgress = original }()
		c.opts.OnProgress = func(p Progress) { p.Received += totalReceived; original(p) }
	}
	for attempt := 0; attempt < 2; attempt++ {
		n, err := c.fetchAcrossNodes(ctx, target, part, a)
		if a.Size == 0 {
			totalReceived += n
			n = totalReceived
		}
		if err != nil {
			return "", c.failure("download_failed", a, n, err)
		}
		ok, err := verify(part, a)
		if err != nil {
			return "", c.failure("download_failed", a, n, err)
		}
		if ok {
			if device {
				if err := updatedownload.Refund(c.opts.AttemptStateDir, key, at); err != nil {
					return "", c.failure("download_failed", a, n, err)
				}
			}
			return part, nil
		}
		if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
			return "", c.failure("download_failed", a, n, err)
		}
		if err := os.Remove(part + ".meta"); err != nil && !os.IsNotExist(err) {
			return "", c.failure("download_failed", a, n, err)
		}
		if !device || attempt == 1 {
			return "", c.failure("integrity_mismatch", a, n, errDigest)
		}
	}
	return "", c.failure("integrity_mismatch", a, 0, errDigest)
}

type metadata struct {
	Size int64  `json:"size"`
	ETag string `json:"etag"`
}

func regular(path string) (os.FileInfo, error) {
	st, err := os.Lstat(path)
	if err == nil && !st.Mode().IsRegular() {
		return nil, errors.New("runtime partial is not a regular file")
	}
	return st, err
}
func verify(path string, a Artifact) (bool, error) {
	st, err := regular(path)
	if os.IsNotExist(err) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if a.Size > 0 && st.Size() != a.Size {
		return false, nil
	}
	f, err := os.Open(path)
	if err != nil {
		return false, err
	}
	defer f.Close()
	h256, h512 := sha256.New(), sha512.New()
	if _, err = io.Copy(io.MultiWriter(h256, h512), f); err != nil {
		return false, err
	}
	if a.SHA256 != "" && !strings.EqualFold(hex.EncodeToString(h256.Sum(nil)), a.SHA256) {
		return false, nil
	}
	if a.Integrity != "" {
		want, err := integrityBytes(a.Integrity)
		if err != nil {
			return false, err
		}
		if !equalBytes(h512.Sum(nil), want) {
			return false, nil
		}
	}
	return a.SHA256 != "" || a.Integrity != "", nil
}
func equalBytes(a, b []byte) bool {
	if len(a) != len(b) {
		return false
	}
	var diff byte
	for i := range a {
		diff |= a[i] ^ b[i]
	}
	return diff == 0
}
func (c *client) prefix(part string, a Artifact) (int64, metadata, error) {
	var meta metadata
	st, err := regular(part)
	if os.IsNotExist(err) {
		return 0, meta, nil
	}
	if err != nil {
		return 0, meta, err
	}
	raw, err := os.ReadFile(part + ".meta")
	if err == nil {
		err = json.Unmarshal(raw, &meta)
	}
	if err != nil || (a.Size > 0 && meta.Size != a.Size) || meta.Size < 0 || meta.ETag == "" || strings.HasPrefix(meta.ETag, "W/") || (meta.Size > 0 && st.Size() >= meta.Size) {
		if err := os.Remove(part); err != nil {
			return 0, meta, err
		}
		return 0, metadata{}, nil
	}
	return st.Size(), meta, nil
}

// fetchAcrossNodes runs fetch up to nodeFetchMax times. Only failures that
// happened before a response body arrived (dial, TLS, header timeout, reset,
// HTTP 5xx) move on to the next attempt, which dials a node not recently failed.
// A body that breaks midway still fails the whole call; the caller's backoff
// resumes it from the partial file.
func (c *client) fetchAcrossNodes(ctx context.Context, target, part string, a Artifact) (int64, error) {
	for try := 1; ; try++ {
		n, err := c.fetch(ctx, target, part, a)
		var ne *nodeError
		if err == nil || !errors.As(err, &ne) {
			return n, err
		}
		if ne.addr.IsValid() {
			avoidNode(ne.addr, c.clock.now())
		}
		c.http.CloseIdleConnections()
		if try >= nodeFetchMax || errors.Is(err, errNoFreshNode) || ctx.Err() != nil || !c.sleep(ctx, time.Second<<(try-1)) {
			return n, err
		}
	}
}

// sleep waits d on the injected clock; false means ctx ended first.
func (c *client) sleep(ctx context.Context, d time.Duration) bool {
	done := make(chan struct{})
	t := c.clock.after(d, func() { close(done) })
	defer t.Stop()
	select {
	case <-done:
		return true
	case <-ctx.Done():
		return false
	}
}

func (c *client) fetch(parent context.Context, target, part string, a Artifact) (int64, error) {
	offset, meta, err := c.prefix(part, a)
	unread := func() int64 {
		if a.Size == 0 {
			return 0
		}
		return offset
	}
	if err != nil {
		return 0, err
	}
	ctx, cancel := context.WithCancelCause(parent)
	defer cancel(nil)
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return unread(), err
	}
	req.Header.Set("Accept-Encoding", "identity")
	if offset > 0 {
		req.Header.Set("Range", fmt.Sprintf("bytes=%d-", offset))
		req.Header.Set("If-Range", meta.ETag)
	}
	resp, remote, err := c.doAddr(req)
	if err != nil {
		if parent.Err() == nil && isNodeFailure(err) {
			err = &nodeError{err: err, addr: remote}
		}
		return unread(), err
	}
	defer func() { _ = resp.Body.Close() }()
	if enc := resp.Header.Get("Content-Encoding"); enc != "" && enc != "identity" {
		return unread(), errors.New("runtime content encoding must be identity")
	}
	flags := os.O_CREATE | os.O_WRONLY
	expected := a.Size
	if expected == 0 && offset > 0 {
		expected = meta.Size
	}
	switch resp.StatusCode {
	case http.StatusOK:
		offset = 0
		if a.Size == 0 && resp.ContentLength > 0 {
			expected = resp.ContentLength
		}
		flags |= os.O_TRUNC
	case http.StatusPartialContent:
		if expected == 0 && a.Size == 0 && offset > 0 {
			var start, end, total int64
			rangeHeader := resp.Header.Get("Content-Range")
			if _, err := fmt.Sscanf(rangeHeader, "bytes %d-%d/%d", &start, &end, &total); err != nil || start != offset || total <= start || end != total-1 || rangeHeader != fmt.Sprintf("bytes %d-%d/%d", start, end, total) {
				return unread(), errors.New("invalid runtime resume response")
			}
			expected = total
		}
		want := fmt.Sprintf("bytes %d-%d/%d", offset, expected-1, expected)
		if resp.Header.Get("Content-Range") != want || (offset > 0 && resp.Header.Get("ETag") != meta.ETag) {
			return unread(), errors.New("invalid runtime resume response")
		}
		flags |= os.O_APPEND
	case http.StatusRequestedRangeNotSatisfiable:
		if err := os.Remove(part); err != nil && !os.IsNotExist(err) {
			return unread(), err
		}
		return unread(), errors.New("runtime range no longer available")
	default:
		err := fmt.Errorf("runtime HTTP %d", resp.StatusCode)
		if resp.StatusCode >= 500 {
			err = &nodeError{err: err, addr: remote}
		}
		return unread(), err
	}
	if expected > 0 && resp.ContentLength >= 0 && resp.ContentLength != expected-offset {
		return unread(), errors.New("runtime response size differs from lock")
	}
	// Refuse symlinks even when a complete partial failed its digest check.
	if _, err := regular(part); err != nil && !os.IsNotExist(err) {
		return unread(), err
	}
	out, err := c.open(part, flags, 0600)
	if err != nil {
		return unread(), err
	}
	defer func() { _ = out.Close() }()
	raw, err := json.Marshal(metadata{Size: expected, ETag: resp.Header.Get("ETag")})
	if err != nil {
		return unread(), err
	}
	if err := writeAtomic(part+".meta", raw); err != nil {
		return unread(), err
	}
	idle := c.clock.after(60*time.Second, func() { cancel(errIdle) })
	defer func() { idle.Stop() }()
	done := offset
	var networkReceived int64
	received := func() int64 {
		if a.Size == 0 {
			return networkReceived
		}
		return done
	}
	last := c.clock.now()
	lastPct := int64(-5)
	buf := make([]byte, 32*1024)
	observe := byteObserver(ctx)
	for {
		n, rerr := resp.Body.Read(buf)
		if n > 0 {
			if observe != nil {
				observe(int64(n))
			}
			networkReceived += int64(n)
			idle.Stop()
			idle = c.clock.after(60*time.Second, func() { cancel(errIdle) })
			if expected > 0 && int64(n) > expected-done {
				return received(), errors.New("runtime download exceeds locked size")
			}
			written, werr := c.write(out, buf[:n])
			done += int64(written)
			if werr != nil {
				return received(), werr
			}
			if written != n {
				return received(), io.ErrShortWrite
			}
			now := c.clock.now()
			pct := int64(0)
			if expected > 0 {
				pct = done * 100 / expected
			}
			if now.Sub(last) >= 2*time.Second || pct-lastPct >= 5 || (expected > 0 && done == expected) {
				if a.Size == 0 {
					c.progress(networkReceived, 0)
				} else {
					c.progress(done, a.Size)
				}
				last = now
				lastPct = pct
			}
		}
		if rerr != nil {
			if cause := context.Cause(ctx); cause != nil {
				return received(), cause
			}
			if !errors.Is(rerr, io.EOF) {
				return received(), rerr
			}
			break
		}
	}
	if err := out.Sync(); err != nil {
		return received(), err
	}
	if expected > 0 && done != expected {
		return received(), io.ErrUnexpectedEOF
	}
	if a.Size == 0 {
		c.progress(networkReceived, 0)
		return networkReceived, nil
	}
	return received(), nil
}
func (c *client) progress(done, total int64) {
	if c.opts.OnProgress != nil {
		c.opts.OnProgress(Progress{Received: done, Total: total})
	}
}
func writeAtomic(path string, raw []byte) error {
	f, err := os.CreateTemp(filepath.Dir(path), ".runtime-meta-*")
	if err != nil {
		return err
	}
	name := f.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err = f.Write(raw); err == nil {
		err = f.Sync()
	}
	if e := f.Close(); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	return os.Rename(name, path)
}

// HTTP trace separates the three phases while sharing the injected clock with
// idle and total deadlines. Transport deadlines remain a second bounded guard.
func (c *client) do(req *http.Request) (*http.Response, error) {
	resp, _, err := c.doAddr(req)
	return resp, err
}

// doAddr is do plus the remote address the connection actually reached, so a
// failed node can be avoided on the next attempt.
func (c *client) doAddr(req *http.Request) (*http.Response, netip.Addr, error) {
	var remote netip.Addr
	ctx, cancel := context.WithCancelCause(req.Context())
	var mu sync.Mutex
	timers := map[string]timer{}
	start := func(key string, d time.Duration, cause error) {
		mu.Lock()
		defer mu.Unlock()
		if old := timers[key]; old != nil {
			old.Stop()
		}
		timers[key] = c.clock.after(d, func() { cancel(cause) })
	}
	stop := func(key string) {
		mu.Lock()
		defer mu.Unlock()
		if old := timers[key]; old != nil {
			old.Stop()
			delete(timers, key)
		}
	}
	trace := &httptrace.ClientTrace{
		ConnectStart: func(network, addr string) { start("dial:"+network+addr, 15*time.Second, errConnect) },
		ConnectDone: func(network, addr string, err error) {
			stop("dial:" + network + addr)
			if ap, perr := netip.ParseAddrPort(addr); err == nil && perr == nil {
				mu.Lock()
				remote = ap.Addr().Unmap()
				mu.Unlock()
			}
		},
		TLSHandshakeStart: func() { start("tls", 15*time.Second, errTLS) },
		TLSHandshakeDone:  func(_ tls.ConnectionState, _ error) { stop("tls") },
		WroteRequest: func(info httptrace.WroteRequestInfo) {
			if info.Err == nil {
				start("headers", 30*time.Second, errHeaders)
			}
		},
	}
	req = req.WithContext(httptrace.WithClientTrace(ctx, trace))
	resp, err := c.http.Do(req)
	mu.Lock()
	for _, t := range timers {
		t.Stop()
	}
	addr := remote
	mu.Unlock()
	if err != nil {
		cause := context.Cause(ctx)
		cancel(nil)
		if cause != nil {
			return nil, addr, cause
		}
		return nil, addr, err
	}
	// Keep this context alive while streaming; closing the body releases it.
	resp.Body = &runtimeResponseBody{ReadCloser: resp.Body, cancel: cancel}
	return resp, addr, nil
}

type runtimeResponseBody struct {
	io.ReadCloser
	cancel context.CancelCauseFunc
}

func (b *runtimeResponseBody) Close() error { err := b.ReadCloser.Close(); b.cancel(nil); return err }
