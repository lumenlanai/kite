package daemon

import (
	"errors"
	"io"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/godbus/dbus/v5"
	"github.com/zalando/go-keyring"
	"go.uber.org/zap"
)

func TestKeyringFallbackClasses(t *testing.T) {
	probe, get, set, timeout := keyringProbe, keyringGet, keyringSet, keyringCallTimeout
	degraded := credFileDegraded.Load()
	t.Cleanup(func() {
		keyringProbe, keyringGet, keyringSet, keyringCallTimeout = probe, get, set, timeout
		credFileDegraded.Store(degraded)
	})
	t.Setenv("KITE_DAEMON_EDITION", "solo")
	for _, tc := range []struct {
		name      string
		probeErr  error
		keyErr    error
		fileOnly  string
		wantEmpty error
	}{
		{name: "probe unavailable", probeErr: io.EOF, wantEmpty: errKeyringEmpty},
		{name: "service missing", keyErr: dbus.Error{Name: "org.freedesktop.DBus.Error.ServiceUnknown"}, wantEmpty: errKeyringEmpty},
		{name: "collection missing", keyErr: dbus.Error{Name: "org.freedesktop.Secret.Error.NoSuchObject"}, wantEmpty: errKeyringEmpty},
		{name: "access denied", keyErr: dbus.Error{Name: "org.freedesktop.DBus.Error.AccessDenied"}, wantEmpty: errKeyringEmpty},
		{name: "collection locked", keyErr: dbus.Error{Name: "org.freedesktop.Secret.Error.IsLocked"}, wantEmpty: errKeyringLocked},
		{name: "unlock cancelled", keyErr: errors.New("failed to unlock correct collection: prompt cancelled"), wantEmpty: errKeyringLocked},
		{name: "file store", fileOnly: "FiLe", wantEmpty: errKeyringEmpty},
		{name: "other error", keyErr: io.EOF, wantEmpty: io.EOF},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
			t.Setenv("KITE_DAEMON_CRED_STORE", tc.fileOnly)
			t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "1")
			keyringProbe = func() error {
				if tc.fileOnly != "" {
					t.Error("file store probed the session bus")
				}
				return tc.probeErr
			}
			keyringGet = func(service, key string) (string, error) {
				if tc.fileOnly != "" || tc.probeErr != nil {
					t.Error("called keyring without an available session bus")
				}
				if service == keyringService || key == keyLegacyDisabled {
					if tc.wantEmpty != io.EOF {
						t.Error("read a legacy slot after an unavailable or locked keyring")
					}
					return "", keyring.ErrNotFound
				}
				return "", tc.keyErr
			}
			keyringSet = func(_, _, _ string) error { return tc.keyErr }
			cfg := &Config{RelayURL: "https://relay.example", Fingerprint: "stable"}
			store := newKeyringStore(cfg)
			wantStatus := tc.wantEmpty
			if wantStatus == errKeyringEmpty {
				wantStatus = nil
			}
			if enrolled, id, err := statusIdentity(cfg); enrolled || id != "" || !errors.Is(err, wantStatus) {
				t.Fatalf("status with empty store: enrolled=%v id=%q err=%v, want %v", enrolled, id, err, wantStatus)
			}
			if tc.wantEmpty == errKeyringLocked {
				if err := ensureCredentials(t.Context(), cfg, zap.NewNop()); !errors.Is(err, errKeyringLocked) {
					t.Fatalf("startup with locked keyring: %v", err)
				}
			}
			if err := store.SaveToken("file-token"); err != nil {
				t.Fatal(err)
			}
			if token, err := store.LoadToken(); err != nil || token != "file-token" {
				t.Fatalf("file credential was not readable: %v", err)
			}
			t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "0")
			if token, err := store.LoadToken(); token != "" || !errors.Is(err, tc.wantEmpty) {
				t.Fatalf("fallback disabled: err=%v, want %v", err, tc.wantEmpty)
			}
			if tc.wantEmpty == io.EOF {
				keyringGet = func(service, key string) (string, error) {
					if service == keyringService && key == "token" {
						return "legacy-token", nil
					}
					return "", io.EOF
				}
				if token, err := store.LoadToken(); err != nil || token != "legacy-token" {
					t.Fatalf("other scoped error hid legacy credential: %v", err)
				}
			}
		})
	}
	t.Run("timeout recovers when the original call returns", func(t *testing.T) {
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
		t.Setenv("KITE_DAEMON_CRED_STORE", "")
		keyringProbe = func() error { return nil }
		keyringCallTimeout = 50 * time.Millisecond
		release := make(chan struct{})
		unblock := sync.OnceFunc(func() { close(release) })
		defer unblock()
		var calls atomic.Int32
		keyringGet = func(_, _ string) (string, error) {
			if calls.Add(1) == 1 {
				<-release
			}
			return "keyring-token", nil
		}
		store := newKeyringStore(&Config{})
		for range 2 {
			if _, err := store.LoadToken(); !errors.Is(err, errKeyringLocked) {
				t.Fatalf("timed-out keyring: %v", err)
			}
		}
		if calls.Load() != 1 {
			t.Fatal("started another keyring call while the first was blocked")
		}
		unblock()
		deadline := time.NewTimer(time.Second)
		defer deadline.Stop()
		poll := time.NewTicker(time.Millisecond)
		defer poll.Stop()
		for keyringStuck.Load() {
			select {
			case <-poll.C:
			case <-deadline.C:
				t.Fatal("keyring stayed locked after the call returned")
			}
		}
		if token, err := store.LoadToken(); err != nil || token != "keyring-token" || calls.Load() != 2 {
			t.Fatalf("keyring did not recover: %v", err)
		}
	})
}
