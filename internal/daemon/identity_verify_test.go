package daemon

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"
)

// Only an explicit relay rejection may discard the local credential.
func TestRelayIdentityVerificationClassification(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		closed       bool
		accepted     bool
		unverifiable bool
	}{
		{name: "matching identity", status: http.StatusOK, body: `{"machineId":"m_fixture","owner":"owner"}`, accepted: true},
		{name: "token rejected", status: http.StatusUnauthorized, body: `{"error":"unauthorized"}`},
		{name: "access forbidden", status: http.StatusForbidden, body: `{"error":"forbidden"}`},
		{name: "identity gone", status: http.StatusGone, body: `{"error":"gone"}`},
		{name: "owner unknown", status: http.StatusConflict, body: `{"error":"owner_unknown"}`, unverifiable: true},
		{name: "relay auth backend unavailable", status: http.StatusServiceUnavailable, body: `{"error":"auth_unavailable"}`, unverifiable: true},
		{name: "relay internal error", status: http.StatusInternalServerError, unverifiable: true},
		{name: "mismatched machine", status: http.StatusOK, body: `{"machineId":"m_other","owner":"owner"}`, unverifiable: true},
		{name: "connection refused", closed: true, unverifiable: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var relay *httptest.Server
			if !tc.closed {
				relay = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path != "/v1/daemon/identity" || r.Header.Get("Authorization") != "Bearer token" {
						t.Errorf("unexpected identity request: %s %s", r.Method, r.URL.Path)
					}
					w.WriteHeader(tc.status)
					_, _ = io.WriteString(w, tc.body)
				}))
				defer relay.Close()
			} else {
				relay = httptest.NewServer(http.NotFoundHandler())
				relay.Close()
			}
			cfg := &Config{RelayURL: relay.URL, Hostname: "fixture", MachineID: "m_fixture"}
			accepted, err := relayAcceptsIdentity(t.Context(), cfg, "token", "m_fixture")
			if tc.unverifiable {
				if !errors.Is(err, errIdentityUnverifiable) || accepted {
					t.Fatalf("want unverifiable, got accepted=%v err=%v", accepted, err)
				}
				return
			}
			if err != nil || accepted != tc.accepted {
				t.Fatalf("want accepted=%v err=nil, got accepted=%v err=%v", tc.accepted, accepted, err)
			}
		})
	}
}

func TestCredentialLoopKeepsCredentialWhenVerificationUnavailable(t *testing.T) {
	t.Setenv(daemonEditionEnv, "solo")
	t.Setenv("KITE_DAEMON_CRED_STORE", "file")
	t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "1")
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	t.Setenv("KITE_DAEMON_TOKEN", "")
	t.Setenv("KITE_DAEMON_MACHINE_ID", "")

	codePath := enrollmentCodeFilePath()
	if err := os.WriteFile(codePath, []byte("fresh-code"), 0o600); err != nil {
		t.Fatal(err)
	}
	var enrollmentCalls, identityCalls atomic.Int32
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/v1/daemon/identity":
			identityCalls.Add(1)
			w.WriteHeader(http.StatusServiceUnavailable)
		default:
			enrollmentCalls.Add(1)
			t.Errorf("unexpected enrollment request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer relay.Close()

	cfg := &Config{RelayURL: relay.URL, Hostname: "fixture", Fingerprint: "fixture-fingerprint"}
	store := newKeyringStore(cfg)
	if err := store.SaveMachineID("m_fixture"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveToken("previous-token"); err != nil {
		t.Fatal(err)
	}

	log, logs := observer.New(zap.WarnLevel)
	if err := ensureCredentials(t.Context(), cfg, zap.New(log)); err != nil {
		t.Fatalf("ensureCredentials: %v", err)
	}
	if cfg.Token != "previous-token" || cfg.MachineID != "m_fixture" {
		t.Fatalf("credentials were not preserved: token=%q machine=%q", cfg.Token, cfg.MachineID)
	}
	if enrollmentCalls.Load() != 0 || identityCalls.Load() != 1 {
		t.Fatalf("enrollment=%d identity=%d, want 0 and 1", enrollmentCalls.Load(), identityCalls.Load())
	}
	if data, err := os.ReadFile(codePath); err != nil || string(data) != "fresh-code" {
		t.Fatalf("the new code must survive an inconclusive check: %q (%v)", data, err)
	}
	if token, err := store.LoadToken(); err != nil || token != "previous-token" {
		t.Fatalf("stored credential changed: %q (%v)", token, err)
	}
	if logs.FilterMessageSnippet("先保留这台电脑原来的接入").Len() != 1 {
		t.Fatal("expected one human-readable notice about keeping the existing connection")
	}
}

func TestStatusVerifyRelayKeepsCredentialWhenUnverifiable(t *testing.T) {
	t.Setenv("KITE_DAEMON_CRED_STORE", "file")
	t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "1")
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
	t.Setenv("KITE_DAEMON_TOKEN", "")
	t.Setenv("KITE_DAEMON_MACHINE_ID", "")
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer relay.Close()
	t.Setenv("KITE_DAEMON_RELAY_URL", "ws"+strings.TrimPrefix(relay.URL, "http")+"/v1/daemon/connect")

	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	store := newKeyringStore(cfg)
	if err := store.SaveMachineID("m_fixture"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveToken("previous-token"); err != nil {
		t.Fatal(err)
	}

	oldOut, oldErr := os.Stdout, os.Stderr
	outR, outW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	errR, errW, err := os.Pipe()
	if err != nil {
		t.Fatal(err)
	}
	os.Stdout, os.Stderr = outW, errW
	exit := runIdentityStatus([]string{"--json", "--verify-relay"})
	os.Stdout, os.Stderr = oldOut, oldErr
	_ = outW.Close()
	_ = errW.Close()
	stdout, _ := io.ReadAll(outR)
	stderr, _ := io.ReadAll(errR)
	_ = outR.Close()
	_ = errR.Close()

	if exit != 3 {
		t.Fatalf("exit = %d, want 3 (unverifiable)", exit)
	}
	if len(strings.TrimSpace(string(stdout))) != 0 {
		t.Fatalf("unverifiable status must not claim an answer: %s", stdout)
	}
	if !strings.Contains(string(stderr), "先保留这台电脑原来的接入") {
		t.Fatalf("missing human-readable notice: %s", stderr)
	}
	if token, err := store.LoadToken(); err != nil || token != "previous-token" {
		t.Fatalf("stored credential changed: %q (%v)", token, err)
	}
}
