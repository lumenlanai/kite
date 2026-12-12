// Package runtimedl defines the shared runtime-download contract for daemon
// installation and the U6 publishing gate. N0 supplies no network implementation;
// N2 implements this API using updatedownload, not a second retry scheduler.
package runtimedl

import (
	"context"
	"crypto/x509"
	"net/http"
	"net/url"
	"time"
)

// Artifact identifies immutable bytes. Path is relative to Options.Source;
// Size and SHA256 come from the compiled lock, never from relay input.
type Artifact struct {
	Path      string
	SHA256    string
	Integrity string
	Size      int64
}

// Progress counts bytes for this artifact, including a validated partial prefix.
type Progress struct {
	Received int64
	Total    int64
}

// Options is shared by daemon and U6. Source is a single HTTPS base; redirects
// must stay HTTPS on that host. DownloadDir contains <sha256>.part and .meta.
// Proxy follows daemon proxy policy; Now supports deterministic budget tests.
// 每个节点拨号 10 s、一次连接最多试 4 个节点；TLS 15 s、响应头 30 s、无字节 60 s、总 4 h。
type Options struct {
	Source      string
	DownloadDir string
	// AllowedHosts 是重定向允许跳到的额外主机（锁定文件里登记的 upstream 主机）。
	// 源站主机永远允许；空 = 只允许源站主机（历史行为）。
	AllowedHosts    []string
	AttemptStateDir string
	Proxy           func(*http.Request) (*url.URL, error) // Same proxy policy as the daemon.
	Now             func() time.Time
	OnProgress      func(Progress)
	// RootCAs 只给本地 httptest 源用（测试走真实 downloader 时信任它的自签证书）；
	// 生产恒为 nil = 系统根证书。它不放宽 HTTPS、主机白名单与重定向限制中的任何一条。
	RootCAs *x509.CertPool
}

// Client fetches one artifact with bounded resume and SHA256 validation. A 200
// response resets any partial prefix. A digest mismatch deletes the partial and
// retries once from zero. Retry accounting is keyed by SHA256 in updatedownload.
// Reset is the explicit user-retry path; NextRetry never overrides daily limits.
// 拿到响应前的失败（拨号、TLS、等响应头超时、5xx）在同一次 Download 内换节点重试，最多 4 次。
type Client interface {
	Download(context.Context, Artifact) (string, error)
	Reset(sha256 string) error
	NextRetry(sha256 string) (time.Time, error)
}

// Constructor is the construction signature N2 must implement as New. Defining
// a function type keeps N0 free of nil-returning or panic-only network stubs.
type Constructor func(Options) (Client, error)
