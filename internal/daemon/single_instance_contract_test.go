package daemon

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/selfupdate"
)

func TestUnknownAndHelpNeverStartDaemon(t *testing.T) {
	for _, tc := range []struct {
		args []string
		code int
	}{
		{[]string{"--help"}, 0}, {[]string{"-h"}, 0}, {[]string{"help"}, 0},
		{[]string{"action"}, 2}, {[]string{"--unknown"}, 2}, {[]string{"service", "run", "extra"}, 2},
		{[]string{"version", "extra"}, 2}, {[]string{"logout", "extra"}, 2},
		{[]string{"service", "unknown"}, 2}, {[]string{"service", "stop", "extra"}, 2},
	} {
		code, handled := runSubcommand(tc.args)
		if !handled || code != tc.code {
			t.Fatalf("%v: code=%d handled=%v", tc.args, code, handled)
		}
	}
}

func TestStartupDefersConfiguredToken(t *testing.T) {
	t.Setenv("KITE_DAEMON_TOKEN", "")
	if err := os.Unsetenv("KITE_DAEMON_TOKEN"); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(t.TempDir(), "daemon.env")
	if err := os.WriteFile(path, []byte("KITE_DAEMON_TOKEN=isolated-fixture\n"), 0600); err != nil {
		t.Fatal(err)
	}
	loadEnvFileFiltered(path, true)
	if _, found := os.LookupEnv("KITE_DAEMON_TOKEN"); found {
		t.Fatal("token loaded before locks")
	}
	loadEnvFile(path)
	if os.Getenv("KITE_DAEMON_TOKEN") != "isolated-fixture" {
		t.Fatal("token not loaded after locks")
	}
}

func TestLockFailureDoesNotRunCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_MANAGED", "")
	t.Setenv("HOME", dir)
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "conf", "daemon.env"))
	holder, held, err := selfupdate.TryInstanceLock(filepath.Join(dir, "conf"), "daemon")
	if err != nil || !held {
		t.Fatalf("hold: %v", err)
	}
	defer holder.Release()
	credentialCalls := 0
	previous := ensureCredentialsAttempt
	ensureCredentialsAttempt = func(context.Context, *Config, *zap.Logger) error {
		credentialCalls++
		return nil
	}
	t.Cleanup(func() { ensureCredentialsAttempt = previous })
	code := runDaemon(context.Background(), zap.NewNop(), ensureCredentialsWithRetry)
	if code == 0 || credentialCalls != 0 {
		t.Fatalf("exit=%d credential calls=%d", code, credentialCalls)
	}
}

func TestNewLockFailureDoesNotRunCredentials(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("TMPDIR", filepath.Join(dir, "scratch"))
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "config"))
	t.Setenv("KITE_DAEMON_TOKEN", "isolated-fixture")
	t.Setenv("KITE_DAEMON_MANAGED", "")
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "conf", "daemon.env"))
	const relay = "ws://127.0.0.1:9/isolated"
	t.Setenv("KITE_DAEMON_RELAY_URL", relay)
	holder, held, err := selfupdate.TryInstanceLock(filepath.Join(dir, ".kite-daemon", "locks"), identityLockRole("relay-wide", relay))
	if err != nil || !held {
		t.Fatalf("hold: %v", err)
	}
	defer holder.Release()
	previous := ensureCredentialsAttempt
	calls := 0
	ensureCredentialsAttempt = func(context.Context, *Config, *zap.Logger) error { calls++; return nil }
	t.Cleanup(func() { ensureCredentialsAttempt = previous })
	if code := runDaemon(context.Background(), zap.NewNop(), ensureCredentialsWithRetry); code == 0 || calls != 0 {
		t.Fatalf("exit=%d credential calls=%d", code, calls)
	}
}

func TestLegacyIdentityLockBlocksBeforeRelay(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("XDG_CACHE_HOME", filepath.Join(dir, "cache"))
	t.Setenv("TMPDIR", filepath.Join(dir, "scratch"))
	if err := os.MkdirAll(filepath.Join(dir, "scratch"), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "conf", "daemon.env"))
	t.Setenv("KITE_DAEMON_RELAY_URL", "ws://127.0.0.1:9/isolated")
	t.Setenv("KITE_DAEMON_TOKEN", "isolated-fixture")
	t.Setenv("KITE_DAEMON_MANAGED", "")
	// 与 waitLegacyIdentityLock 同一取法：macOS 的用户缓存目录在 $HOME/Library/Caches，不看 XDG_CACHE_HOME。
	cacheBase, err := os.UserCacheDir()
	if err != nil {
		t.Fatal(err)
	}
	holder, held, err := selfupdate.TryInstanceLock(filepath.Join(cacheBase, "kite-daemon"), identityLockRole("old-id", "ws://127.0.0.1:9/isolated"))
	if err != nil || !held {
		t.Fatalf("hold: %v", err)
	}
	defer holder.Release()
	ctx, cancel := context.WithCancel(context.Background())
	called := make(chan struct{})
	done := make(chan int, 1)
	go func() {
		done <- runDaemon(ctx, zap.NewNop(), func(_ context.Context, cfg *Config, _ *zap.Logger) error {
			cfg.MachineID = "old-id"
			close(called)
			return nil
		})
	}()
	select {
	case <-called:
	case <-time.After(3 * time.Second):
		cancel()
		t.Fatal("credentials not called")
	}
	select {
	case <-done:
		cancel()
		t.Fatal("legacy lock did not block")
	case <-time.After(100 * time.Millisecond):
	}
	cancel()
	select {
	case code := <-done:
		if code == 0 {
			t.Fatal("cancelled wait succeeded")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("wait did not stop")
	}
}

func TestManagedLockTakesOverAfterRelease(t *testing.T) {
	t.Setenv("KITE_DAEMON_MANAGED", "1")
	old := instanceLockRetry
	instanceLockRetry = 20 * time.Millisecond
	t.Cleanup(func() { instanceLockRetry = old })
	dir := t.TempDir()
	holder, held, err := selfupdate.TryInstanceLock(dir, "daemon")
	if err != nil || !held {
		t.Fatalf("holder: %v", err)
	}
	done := make(chan bool, 1)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	go func() {
		release, ok := waitLockAt(ctx, zap.NewNop(), dir, "daemon", "busy")
		if ok {
			release()
		}
		done <- ok
	}()
	select {
	case <-done:
		t.Fatal("took a held lock")
	case <-time.After(30 * time.Millisecond):
	}
	holder.Release()
	select {
	case ok := <-done:
		if !ok {
			t.Fatal("did not take over")
		}
	case <-ctx.Done():
		t.Fatal("takeover timed out")
	}
}

func TestManualLockOwnerAndUnknown(t *testing.T) {
	t.Setenv("KITE_DAEMON_MANAGED", "")
	dir := t.TempDir()
	lock, held, err := selfupdate.TryInstanceLock(dir, "daemon")
	if err != nil || !held {
		t.Fatalf("lock: %v", err)
	}
	defer lock.Release()
	for _, tc := range []struct {
		clear bool
		want  string
	}{{false, "PID " + strconv.Itoa(os.Getpid())}, {true, "持锁进程未知"}} {
		if tc.clear {
			f, err := os.OpenFile(filepath.Join(dir, "daemon.lock"), os.O_WRONLY, 0)
			if err != nil {
				t.Fatal(err)
			}
			_, err = f.WriteAt([]byte("{}\n"), 1)
			_ = f.Close()
			if err != nil {
				t.Fatal(err)
			}
		}
		old := os.Stderr
		r, w, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		os.Stderr = w
		_, ok := waitLockAt(context.Background(), zap.NewNop(), dir, "daemon", "busy")
		os.Stderr = old
		_ = w.Close()
		output, _ := io.ReadAll(r)
		_ = r.Close()
		if ok || !strings.Contains(string(output), tc.want) || !strings.Contains(string(output), "先停掉") {
			t.Fatalf("ok=%v output=%s", ok, output)
		}
	}
}
