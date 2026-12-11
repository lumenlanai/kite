package runtimedl

import (
	"context"
	"crypto/sha256"
	"crypto/sha512"
	"crypto/tls"
	"encoding/base64"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

func artifact(body string) Artifact {
	return Artifact{Path: "node/v24/node.tar.gz", SHA256: fmt.Sprintf("%x", sha256.Sum256([]byte(body))), Size: int64(len(body))}
}
func fixture(t *testing.T, h http.HandlerFunc) (*client, *httptest.Server) {
	t.Helper()
	srv := httptest.NewTLSServer(h)
	t.Cleanup(srv.Close)
	root := t.TempDir()
	v, err := New(Options{Source: srv.URL + "/runtimes/", DownloadDir: filepath.Join(root, ".dl"), AttemptStateDir: root})
	if err != nil {
		t.Fatal(err)
	}
	c := v.(*client)
	tr := c.http.Transport.(*http.Transport)
	tr.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
	t.Cleanup(tr.CloseIdleConnections)
	return c, srv
}
func TestGT_SRC_4_NoDowngrade(t *testing.T) {
	c, srv := fixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("no request expected") })
	req, err := http.NewRequestWithContext(context.Background(), http.MethodGet, srv.URL, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.URL.Scheme = "http"
	if err := c.http.CheckRedirect(req, []*http.Request{{}}); err == nil {
		t.Fatal("HTTPS downgrade accepted")
	}
}

func TestRejectUnsafePathsAndSource(t *testing.T) {
	for _, source := range []string{"http://example.com/", "https://u:p@example.com/", "https://example.com/?x=y", "https://example.com/#f", "https://example.com/no-slash"} {
		if _, err := New(Options{Source: source, DownloadDir: "dl", AttemptStateDir: "state"}); err == nil {
			t.Fatalf("source accepted %s", source)
		}
	}
	c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unsafe artifact sent request") })
	for _, path := range []string{"../x", "/x", "https://outside/x", "x/../y", "x/%2e%2e/y", "x?y", "x#y", "x\\y", "//host/x", "x//y"} {
		a := artifact("node")
		a.Path = path
		if _, err := c.Download(context.Background(), a); err == nil {
			t.Fatalf("path accepted %q", path)
		}
	}
}
func TestGT_ATOM_2_Resume(t *testing.T) {
	body := "abcdefghij"
	var calls, transferred atomic.Int64
	c, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
		n := calls.Add(1)
		w.Header().Set("ETag", `"immutable"`)
		if n == 1 {
			w.Header().Set("Content-Length", "10")
			k, _ := io.WriteString(w, body[:4])
			transferred.Add(int64(k))
			return
		}
		if r.Header.Get("Range") != "bytes=4-" || r.Header.Get("If-Range") != `"immutable"` {
			t.Errorf("resume headers %v", r.Header)
		}
		w.Header().Set("Content-Range", "bytes 4-9/10")
		w.WriteHeader(206)
		k, _ := io.WriteString(w, body[4:])
		transferred.Add(int64(k))
	})
	var observed, progress int64
	resumeCtx := WithByteObserver(context.Background(), func(n int64) { observed += n })
	c.opts.OnProgress = func(p Progress) { progress = p.Received }
	a := artifact(body)
	if _, err := c.Download(resumeCtx, a); err == nil {
		t.Fatal("interruption succeeded")
	}
	if err := c.Reset(a.SHA256); err != nil {
		t.Fatal(err)
	}
	observed = 0
	p, err := c.Download(resumeCtx, a)
	if err != nil {
		t.Fatal(err)
	}
	got, _ := os.ReadFile(p)
	if string(got) != body || calls.Load() != 2 || transferred.Load() != 10 || observed != 6 || progress != 10 {
		t.Fatalf("bytes=%q calls=%d transferred=%d observed=%d progress=%d", got, calls.Load(), transferred.Load(), observed, progress)
	}
	observed = 0
	if _, err := c.Download(resumeCtx, a); err != nil || observed != 0 || calls.Load() != 2 {
		t.Fatalf("cached download observed=%d: %v", observed, err)
	}
	t.Run("integrity-resume-counts-new-bytes", func(t *testing.T) {
		var calls int
		d, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) {
			calls++
			w.Header().Set("ETag", `"locked"`)
			if calls == 1 {
				w.Header().Set("Content-Length", "10")
				_, _ = io.WriteString(w, body[:4])
				return
			}
			if r.Header.Get("Range") != "bytes=4-" || r.Header.Get("If-Range") != `"locked"` {
				t.Errorf("range headers %v", r.Header)
			}
			w.Header().Set("Content-Range", "bytes 4-9/10")
			w.WriteHeader(http.StatusPartialContent)
			_, _ = io.WriteString(w, body[4:])
		})
		var count int64
		d.opts.OnProgress = func(p Progress) { count = p.Received }
		h := sha512.Sum512([]byte(body))
		a := Artifact{Path: "pkg.tgz", Integrity: "sha512-" + base64.StdEncoding.EncodeToString(h[:])}
		if _, err := d.Download(context.Background(), a); err == nil {
			t.Fatal("interrupted transfer succeeded")
		}
		if err := d.Reset(artifactKey(a)); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Download(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		if count != 6 {
			t.Fatalf("resumed received %d, want 6", count)
		}
	})
	t.Run("both-digests", func(t *testing.T) {
		d, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, body) })
		a := artifact(body)
		h := sha512.Sum512([]byte(body))
		a.Integrity = "sha512-" + base64.StdEncoding.EncodeToString(h[:])
		if _, err := d.Download(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		other := sha512.Sum512([]byte("another body"))
		a.Integrity = "sha512-" + base64.StdEncoding.EncodeToString(other[:])
		if _, err := d.Download(context.Background(), a); err == nil {
			t.Fatal("accepted wrong second digest")
		}
	})
	t.Run("missing-integrity", func(t *testing.T) {
		d, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) { t.Error("unexpected download") })
		if _, err := d.Download(context.Background(), Artifact{Path: "pkg.tgz"}); err == nil {
			t.Fatal("accepted missing digest")
		}
	})
	for _, tc := range []struct {
		name, served string
		valid        bool
	}{{"integrity-valid", body, true}, {"integrity-tampered", "abcdefghik", false}} {
		t.Run(tc.name, func(t *testing.T) {
			d, _ := fixture(t, func(w http.ResponseWriter, r *http.Request) { _, _ = io.WriteString(w, tc.served) })
			var actual, network int64
			ctx := WithByteObserver(context.Background(), func(n int64) { network += n })
			d.opts.OnProgress = func(p Progress) { actual = p.Received }
			h := sha512.Sum512([]byte(body))
			a := Artifact{Path: "pkg.tgz", Integrity: "sha512-" + base64.StdEncoding.EncodeToString(h[:])}
			path, err := d.Download(ctx, a)
			if tc.valid {
				if err != nil {
					t.Fatal(err)
				}
				b, err := os.ReadFile(path)
				if err != nil || string(b) != body {
					t.Fatalf("content %q: %v", b, err)
				}
				if actual != int64(len(body)) || network != int64(len(body)) {
					t.Fatalf("received %d, want %d", actual, len(body))
				}
			} else {
				if e, ok := err.(*Error); !ok || e.Reason != "integrity_mismatch" {
					t.Fatalf("tampered content accepted: %v", err)
				}
				if actual != int64(2*len(body)) || network != int64(2*len(body)) {
					t.Fatalf("retry received %d, want %d", actual, 2*len(body))
				}
			}
		})
	}
}

// 判据 C2：下载源某个节点连不上时，同一次 Download 里换节点，所有地址都失败才报 download_failed。
// 坏节点用文档保留地址 192.0.2.x；好节点是本地 httptest（证书含 example.com）。
func TestDownloadSkipsUnreachableNode(t *testing.T) {
	type rig struct {
		c      *client
		dials  []string
		sleeps []time.Duration
		hits   atomic.Int64
	}
	setup := func(t *testing.T, bodies map[string]string, status func(n int64) int, local, public []string) *rig {
		t.Helper()
		nodeAvoid.mu.Lock()
		nodeAvoid.m = map[netip.Addr]time.Time{}
		nodeAvoid.mu.Unlock()
		r := &rig{}
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
			if code := status(r.hits.Add(1)); code != 200 {
				w.WriteHeader(code)
				return
			}
			_, _ = io.WriteString(w, bodies[strings.TrimPrefix(req.URL.Path, "/runtimes/")])
		}))
		t.Cleanup(srv.Close)
		_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
		root := t.TempDir()
		v, err := New(Options{Source: "https://example.com:" + port + "/runtimes/", DownloadDir: filepath.Join(root, ".dl"), AttemptStateDir: root})
		if err != nil {
			t.Fatal(err)
		}
		r.c = v.(*client)
		tr := r.c.http.Transport.(*http.Transport)
		tr.Proxy = nil
		tr.TLSClientConfig = &tls.Config{RootCAs: srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs}
		t.Cleanup(tr.CloseIdleConnections)
		addrs := func(list []string) func(context.Context, string) ([]netip.Addr, error) {
			return func(context.Context, string) ([]netip.Addr, error) {
				var out []netip.Addr
				for _, a := range list {
					out = append(out, netip.MustParseAddr(a))
				}
				return out, nil
			}
		}
		r.c.nodes = &nodeDialer{resolve: addrs(local), fallback: addrs(public), now: time.Now, dial: func(ctx context.Context, network, addr string) (net.Conn, error) {
			host, _, _ := net.SplitHostPort(addr)
			r.dials = append(r.dials, host)
			if strings.HasPrefix(host, "192.0.2.") {
				return nil, errors.New("i/o timeout")
			}
			return (&net.Dialer{}).DialContext(ctx, "tcp", srv.Listener.Addr().String())
		}}
		real := r.c.clock.after
		r.c.clock.after = func(d time.Duration, f func()) timer {
			if d > 4*time.Second {
				return real(d, f)
			}
			r.sleeps = append(r.sleeps, d)
			go f()
			return time.NewTimer(time.Hour)
		}
		return r
	}
	ok := func(int64) int { return 200 }
	t.Run("skips-dead-node-and-remembers-it", func(t *testing.T) {
		a1, a2 := artifact("first-body"), artifact("second-body")
		a1.Path, a2.Path = "n/one.tgz", "n/two.tgz"
		r := setup(t, map[string]string{"n/one.tgz": "first-body", "n/two.tgz": "second-body"}, ok, []string{"192.0.2.1", "127.0.0.1"}, nil)
		if _, err := r.c.Download(context.Background(), a1); err != nil {
			t.Fatal(err)
		}
		r.c.http.CloseIdleConnections()
		if _, err := r.c.Download(context.Background(), a2); err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(r.dials, ","); got != "192.0.2.1,127.0.0.1,127.0.0.1" {
			t.Fatalf("dial order %s", got)
		}
	})
	t.Run("public-resolvers-supply-a-new-node", func(t *testing.T) {
		r := setup(t, map[string]string{"node/v24/node.tar.gz": "payload"}, ok, []string{"192.0.2.1"}, []string{"127.0.0.1"})
		if _, err := r.c.Download(context.Background(), artifact("payload")); err != nil {
			t.Fatal(err)
		}
	})
	t.Run("all-nodes-dead-fails-bounded", func(t *testing.T) {
		r := setup(t, nil, ok, []string{"192.0.2.1"}, []string{"192.0.2.2"})
		_, err := r.c.Download(context.Background(), artifact("payload"))
		var re *Error
		if !errors.As(err, &re) || re.Reason != "download_failed" || !errors.Is(err, errNoFreshNode) {
			t.Fatalf("want download_failed over errNoFreshNode, got %v", err)
		}
		if len(r.dials) == 0 || len(r.dials) > 6 || len(r.sleeps) > 3 {
			t.Fatalf("dials=%v sleeps=%v", r.dials, r.sleeps)
		}
	})
	t.Run("5xx-retries-within-one-download", func(t *testing.T) {
		r := setup(t, map[string]string{"node/v24/node.tar.gz": "payload"}, func(n int64) int {
			if n == 1 {
				return http.StatusServiceUnavailable
			}
			return 200
		}, []string{"127.0.0.1"}, nil)
		if _, err := r.c.Download(context.Background(), artifact("payload")); err != nil {
			t.Fatal(err)
		}
		if r.hits.Load() != 2 || len(r.sleeps) != 1 {
			t.Fatalf("hits=%d sleeps=%v", r.hits.Load(), r.sleeps)
		}
	})
}
