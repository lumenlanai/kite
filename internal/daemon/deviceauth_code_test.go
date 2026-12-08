package daemon

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/ext/daemonext"
)

func TestDaemonEnrollsFromCodeFile(t *testing.T) {
	t.Setenv("KITE_DAEMON_EDITION", "solo")
	t.Setenv("KITE_DAEMON_CRED_STORE", "")
	dir := t.TempDir()
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	codePath := filepath.Join(dir, "enroll-code")
	saved := map[string]string{}
	originalSet, originalProbe := keyringSet, keyringProbe
	t.Cleanup(func() { keyringSet, keyringProbe = originalSet, originalProbe })
	keyringProbe = func() error { return nil }
	keyringSet = func(service, key, value string) error {
		if _, err := os.Stat(codePath); err != nil {
			t.Errorf("code removed before credential persistence: %v", err)
		}
		saved[key] = value
		return nil
	}
	if err := os.WriteFile(codePath, []byte("test-code"), 0600); err != nil {
		t.Fatal(err)
	}
	type enrollmentRequest struct {
		Code        string   `json:"code"`
		MachineID   string   `json:"machineId"`
		Hostname    string   `json:"hostname"`
		Fingerprint string   `json:"fingerprint"`
		Agents      []string `json:"agents"`
		OS          string   `json:"os"`
	}
	gotRequest := make(chan enrollmentRequest, 1)
	var identityRequests, startupIdentityRequests atomic.Int32
	var quotaFull atomic.Bool
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/v1/daemon/identity" {
			switch r.Header.Get("Authorization") {
			case "Bearer existing-token":
				startupIdentityRequests.Add(1)
				_, _ = w.Write([]byte(`{"machineId":"m_existing","owner":"solo_fixture"}`))
			case "Bearer token":
				identityRequests.Add(1)
				_, _ = w.Write([]byte(`{"machineId":"m_result","owner":"solo_fixture"}`))
			default:
				w.WriteHeader(http.StatusUnauthorized)
			}
			return
		}
		if r.Method != http.MethodPost || r.URL.Path != "/v1/machines/enroll-code" {
			t.Errorf("unexpected enrollment request: %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		var request enrollmentRequest
		if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
			t.Error(err)
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		select {
		case gotRequest <- request:
		default:
			t.Error("previous enrollment request was not consumed by the test")
			w.WriteHeader(http.StatusConflict)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		if quotaFull.Load() {
			w.WriteHeader(http.StatusPaymentRequired)
			_, _ = w.Write([]byte(`{"error":"电脑名额已满","upgrade":{"reason":"machine_quota_exceeded","maxMachines":20,"currentMachines":20}}`))
			return
		}
		_, _ = w.Write([]byte(`{"machineId":"m_result","token":"token"}`))
	}))
	defer server.Close()
	cfg := &Config{RelayURL: server.URL, MachineID: "m_test", Hostname: "host", Fingerprint: "fingerprint", Agents: []string{"opencode"}}
	t.Setenv("KITE_DAEMON_ACCOUNT_BASE_URL", server.URL+"/unused-account")
	ConfigureAccountEnrollment(cfg)
	if enrollmentRefresh(cfg, newKeyringStore(cfg), zap.NewNop()) != nil {
		t.Fatal("solo registered account refresh")
	}
	if enrollers := daemonEnrollers(cfg, zap.NewNop()); len(enrollers) != 1 || enrollers[0].Name() != "code" {
		t.Fatal("solo must only register code enrollment")
	}
	token, machineID, refresh, err := RunDeviceEnrollment(context.Background(), cfg, zap.NewNop())
	if err != nil {
		t.Fatal(err)
	}
	if token != "token" || machineID != "m_result" || refresh != "" {
		t.Fatalf("unexpected enrollment result")
	}
	if saved["token"] != "token" || saved["machine-id"] != "m_result" {
		t.Fatal("credentials were not persisted")
	}
	got := <-gotRequest
	if got.Code != "test-code" || got.MachineID != "m_test" || got.Hostname != "host" || got.Fingerprint != "fingerprint" || !reflect.DeepEqual(got.Agents, []string{"opencode"}) {
		t.Fatal("enrollment request omitted fields")
	}
	if _, err := os.Stat(codePath); !os.IsNotExist(err) {
		t.Fatalf("code file remains: %v", err)
	}

	t.Run("quota denial records enrollment status", func(t *testing.T) {
		quotaFull.Store(true)
		defer quotaFull.Store(false)
		t.Setenv("KITE_DAEMON_CRED_STORE", "file")
		t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "1")
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
		t.Setenv("KITE_DAEMON_RELAY_URL", "ws"+strings.TrimPrefix(server.URL, "http")+"/v1/daemon/connect")
		t.Setenv("KITE_DAEMON_TOKEN", "")
		cfg, err := LoadConfig()
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(enrollmentCodeFilePath(), []byte("quota-code"), 0600); err != nil {
			t.Fatal(err)
		}
		logger, logs := observer.New(zap.InfoLevel)
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		done := make(chan error, 1)
		go func() { done <- ensureCredentialsWithRetry(ctx, cfg, zap.New(logger)) }()
		deadline := time.Now().Add(3 * time.Second)
		for logs.FilterField(zap.String("reason", "machine_quota_exceeded")).Len() == 0 && time.Now().Before(deadline) {
			time.Sleep(10 * time.Millisecond)
		}
		cancel()
		if err := <-done; !errors.Is(err, context.Canceled) {
			t.Fatalf("expected to keep retrying: %v", err)
		}
		select {
		case request := <-gotRequest:
			if request.OS == "" || request.OS != daemonext.EnrollmentOS() {
				t.Fatalf("enrollment OS = %q", request.OS)
			}
		default:
			t.Fatal("daemon did not call the enrollment endpoint")
		}
		read, write, err := os.Pipe()
		if err != nil {
			t.Fatal(err)
		}
		defer read.Close()
		old := os.Stdout
		os.Stdout = write
		exit := runIdentityStatus([]string{"--json"})
		os.Stdout = old
		_ = write.Close()
		body, _ := io.ReadAll(read)
		if exit != 0 || !strings.Contains(string(body), `"enrolled":false`) ||
			!strings.Contains(string(body), `"enrollProblem":"machine_quota_exceeded"`) ||
			!strings.Contains(string(body), `"enrollLimit":{"max":20,"current":20}`) {
			t.Fatalf("unexpected status: exit=%d %s", exit, body)
		}
	})

	t.Run("unlink_failure_keeps_credentials_and_truncates", func(t *testing.T) {
		if runtime.GOOS != "linux" || os.Geteuid() == 0 {
			t.Log("read-only directory cannot reliably reject unlink for this process; report this environment")
			return
		}
		readonlyDir := t.TempDir()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(readonlyDir, "daemon.env"))
		file := filepath.Join(readonlyDir, "enroll-code")
		if err := os.WriteFile(file, []byte("readonly-code"), 0600); err != nil {
			t.Fatal(err)
		}
		previousSet := keyringSet
		t.Cleanup(func() { keyringSet = previousSet; _ = os.Chmod(readonlyDir, 0700) })
		persisted := map[string]string{}
		keyringSet = func(service, key, value string) error {
			persisted[key] = value
			if key == "token" {
				if err := os.Chmod(readonlyDir, 0500); err != nil {
					return err
				}
			}
			return nil
		}
		tok, id, _, err := RunDeviceEnrollment(context.Background(), cfg, zap.NewNop())
		if err != nil || tok != "token" || id != "m_result" {
			t.Fatalf("enroll after unlink failure: %v", err)
		}
		info, err := os.Stat(file)
		if err != nil || info.Size() != 0 {
			t.Fatalf("code was not truncated: %v", err)
		}
		if persisted["token"] != "token" || persisted["machine-id"] != "m_result" {
			t.Fatal("credentials not persisted")
		}
		<-gotRequest
	})
	t.Run("consumed_code_is_not_retried_after_persistence_failure", func(t *testing.T) {
		failureDir := t.TempDir()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(failureDir, "daemon.env"))
		t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "0")
		path := filepath.Join(failureDir, "enroll-code")
		if err := os.WriteFile(path, []byte("one-use-code"), 0600); err != nil {
			t.Fatal(err)
		}
		previousSet := keyringSet
		t.Cleanup(func() { keyringSet = previousSet })
		keyringSet = func(_, key, _ string) error {
			if key == "token" {
				return errors.New("credential store unavailable")
			}
			return nil
		}
		if _, _, _, err := RunDeviceEnrollment(context.Background(), cfg, zap.NewNop()); err == nil {
			t.Fatal("credential save failure was ignored")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("consumed code remains available for retry: %v", err)
		}
		<-gotRequest
	})
	t.Run("startup_with_credentials_does_not_enroll_again", func(t *testing.T) {
		startupDir := t.TempDir()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(startupDir, "daemon.env"))
		path := filepath.Join(startupDir, "enroll-code")
		if err := os.WriteFile(path, []byte("already-consumed"), 0600); err != nil {
			t.Fatal(err)
		}
		previousSet := keyringSet
		t.Cleanup(func() { keyringSet = previousSet })
		keyringSet = func(string, string, string) error { return nil }
		existing := &Config{RelayURL: server.URL, Token: "existing-token", MachineID: "m_existing", Fingerprint: "stable"}
		if err := ensureCredentials(context.Background(), existing, zap.NewNop()); err != nil {
			t.Fatal(err)
		}
		if startupIdentityRequests.Load() != 1 {
			t.Fatal("retaining an existing credential must verify its relay identity once")
		}
		if existing.Token != "existing-token" || existing.MachineID != "m_existing" {
			t.Fatal("existing credentials changed")
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("dead code was not removed: %v", err)
		}
		select {
		case <-gotRequest:
			t.Fatal("already enrolled machine sent another enrollment request")
		default:
		}
	})

	t.Run("container_code_wins_over_stale_stored_token", func(t *testing.T) {
		containerDir := t.TempDir()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(containerDir, "daemon.env"))
		path := filepath.Join(containerDir, "enroll-code")
		if err := os.WriteFile(path, []byte("fresh-code"), 0600); err != nil {
			t.Fatal(err)
		}
		previousSet, previousGet := keyringSet, keyringGet
		t.Cleanup(func() { keyringSet, keyringGet = previousSet, previousGet })
		stored := map[string]string{"token": "stale-token", "machine-id": "m_old"}
		keyringGet = func(_, key string) (string, error) { return stored[key], nil }
		keyringSet = func(_, key, value string) error { stored[key] = value; return nil }
		containerCfg := &Config{RelayURL: server.URL, ContainerMode: true, Hostname: "host", Fingerprint: "fingerprint", Agents: []string{"opencode"}}
		if err := ensureCredentials(context.Background(), containerCfg, zap.NewNop()); err != nil {
			t.Fatal(err)
		}
		select {
		case got := <-gotRequest:
			if got.Code != "fresh-code" {
				t.Fatalf("enrolled with %q", got.Code)
			}
		default:
			t.Fatal("container with a fresh code reused the stored token instead of enrolling")
		}
		if containerCfg.Token != "token" || stored["token"] != "token" || stored["machine-id"] != "m_result" {
			t.Fatalf("stored credentials not replaced: cfg=%q stored=%q", containerCfg.Token, stored["token"])
		}
		if _, err := os.Stat(path); !os.IsNotExist(err) {
			t.Fatalf("code file remains: %v", err)
		}
	})

	if err := os.WriteFile(codePath, []byte("retry-code"), 0600); err != nil {
		t.Fatal(err)
	}
	rejected := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { w.WriteHeader(http.StatusServiceUnavailable) }))
	defer rejected.Close()
	cfg.RelayURL = rejected.URL
	if _, _, _, err := RunDeviceEnrollment(context.Background(), cfg, zap.NewNop()); err == nil {
		t.Fatal("expected enrollment failure")
	}
	if _, err := os.Stat(codePath); err != nil {
		t.Fatalf("code unexpectedly removed after failed enrollment: %v", err)
	}

	t.Run("rejected code is not retried", func(t *testing.T) {
		if enrollCodeInvalidError != ext.EnrollCodeInvalid {
			t.Fatal("daemon and relay error codes differ")
		}
		var requests, responseStatus atomic.Int32
		responseStatus.Store(http.StatusForbidden)
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			requests.Add(1)
			w.WriteHeader(int(responseStatus.Load()))
			if responseStatus.Load() != http.StatusConflict {
				_, _ = w.Write([]byte(`{"error":"` + ext.EnrollCodeInvalid + `"}`))
			}
		}))
		defer server.Close()
		cfg := &Config{RelayURL: server.URL}
		enroller := codeEnroller{cfg: cfg, log: zap.NewNop()}
		acquire := func() error {
			_, err := enroller.Acquire(t.Context(), configEnrollHost{cfg: cfg})
			return err
		}
		if err := acquire(); !errors.Is(err, errEnrollCodeRejected) {
			t.Fatalf("invalid code rejection: %v", err)
		}
		if _, err := os.Stat(codePath); !os.IsNotExist(err) || !enrollCodeRejected() {
			t.Fatalf("rejected code was not replaced by a marker: %v", err)
		}
		marker, err := os.ReadFile(enrollCodeRejectedPath())
		if err != nil {
			t.Fatal(err)
		}
		if _, err := time.Parse(time.RFC3339, strings.TrimSpace(string(marker))); err != nil {
			t.Fatalf("bad rejection timestamp: %v", err)
		}
		if err := acquire(); !errors.Is(err, daemonext.ErrEnrollNotApplicable) || requests.Load() != 1 {
			t.Fatalf("rejected code retried: requests=%d err=%v", requests.Load(), err)
		}
		if err := os.WriteFile(codePath, []byte("fresh-code"), 0600); err != nil {
			t.Fatal(err)
		}
		responseStatus.Store(http.StatusGone)
		if err := acquire(); !errors.Is(err, errEnrollCodeRejected) || requests.Load() != 2 {
			t.Fatalf("marker blocked fresh code: requests=%d err=%v", requests.Load(), err)
		}
		clearEnrollCodeRejected()
		if err := os.WriteFile(codePath, []byte("conflict-code"), 0600); err != nil {
			t.Fatal(err)
		}
		responseStatus.Store(http.StatusConflict)
		if err := acquire(); err == nil || errors.Is(err, errEnrollCodeRejected) || requests.Load() != 3 {
			t.Fatalf("unexpected enrollment conflict: requests=%d err=%v", requests.Load(), err)
		}
		if !enrollmentCodePresent() || enrollCodeRejected() {
			t.Fatal("conflict removed the code or marked it rejected")
		}
	})

	cfg.RelayURL, cfg.Token, cfg.MachineID = server.URL, token, machineID
	previousGet := keyringGet
	t.Cleanup(func() { keyringGet = previousGet })
	keyringGet = func(_, key string) (string, error) { return saved[key], nil }
	link := &RelayLink{cfg: cfg, log: zap.NewNop()}
	owner := newSecretOwnerSub(link, newKeyringStore(cfg))
	for range 2 {
		if got, err := owner.get(t.Context()); err != nil || got != "solo_fixture" {
			t.Fatalf("solo owner from relay: got %q, err %v", got, err)
		}
	}
	if got := identityRequests.Load(); got != 1 {
		t.Fatalf("solo identity requests: got %d, want 1", got)
	}
	if _, ok := saved["owner-sub"]; ok {
		t.Fatal("solo owner persisted in the credential store")
	}

	t.Setenv(daemonEditionEnv, "bridge")
	if err := ApplyOptions(bridgeFixtureOptions()); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ApplyOptions(Options{}) })
	owner = newSecretOwnerSub(link, newKeyringStore(cfg))
	if _, err := owner.get(t.Context()); !errors.Is(err, errOwnerNeedsLogin) || identityRequests.Load() != 1 {
		t.Fatalf("bridge owner: got error %v and %d relay requests, want login required and one prior request", err, identityRequests.Load())
	}
}

func TestCredentialLoopWaitsForEnrollment(t *testing.T) {
	const recovered = "replacement-code"
	for _, tc := range []struct {
		name, code, hint string
		firstStatus      int
		wantWait         time.Duration
		removed, saved   bool
	}{
		{name: "rejected code waits for replacement", code: "old-code", firstStatus: 403, wantWait: time.Second, hint: "这条接入命令已失效"},
		{name: "rate limited waits for remaining window", code: recovered, firstStatus: 429, wantWait: 487 * time.Second},
		{name: "removed without a code stays removed", removed: true, saved: true},
		{name: "code recovers locally removed machine", code: recovered, removed: true, saved: true},
		{name: "code recovers remotely removed machine", code: recovered, saved: true},
		{name: "no device authorization waits for a code", wantWait: time.Second, hint: "这台电脑还没接入"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv(daemonEditionEnv, "solo")
			t.Setenv("KITE_DAEMON_CRED_STORE", "file")
			t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "1")
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.env"))
			codePath := enrollmentCodeFilePath()
			writeCode := func(code string) {
				t.Helper()
				if err := os.WriteFile(codePath, []byte(code), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			if tc.code != "" {
				writeCode(tc.code)
			}
			var enrollmentCalls, identityCalls atomic.Int32
			relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				switch {
				case r.Method == http.MethodGet && r.URL.Path == "/v1/daemon/identity":
					identityCalls.Add(1)
					if r.Header.Get("Authorization") != "Bearer previous-token" {
						t.Error("identity check did not use the local machine credential")
					}
					w.WriteHeader(http.StatusUnauthorized)
				case r.Method == http.MethodPost && r.URL.Path == "/v1/machines/enroll-code":
					attempt := enrollmentCalls.Add(1)
					var request struct{ Code, MachineID string }
					if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
						t.Error(err)
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					if tc.saved && request.MachineID != "m_fixture" {
						t.Error("re-enrollment lost the machine ID")
					}
					if attempt == 1 && tc.firstStatus != 0 {
						if request.Code != tc.code {
							t.Error("the initial code was not sent")
						}
						if tc.firstStatus == http.StatusTooManyRequests {
							w.Header().Set("Retry-After", "487")
						}
						w.WriteHeader(tc.firstStatus)
						return
					}
					if request.Code != recovered {
						t.Error("retired code was sent again")
						w.WriteHeader(http.StatusBadRequest)
						return
					}
					_, _ = w.Write([]byte(`{"machineId":"m_fixture","token":"recovered-token"}`))
				default:
					t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					w.WriteHeader(http.StatusNotFound)
				}
			}))
			defer relay.Close()
			cfg := &Config{RelayURL: relay.URL, Hostname: "fixture", Fingerprint: "fixture-fingerprint"}
			store := newKeyringStore(cfg)
			if tc.saved {
				if err := store.SaveMachineID("m_fixture"); err != nil {
					t.Fatal(err)
				}
				if err := store.SaveToken("previous-token"); err != nil {
					t.Fatal(err)
				}
			}
			if tc.removed {
				if err := writeRemovedMarker("m_fixture"); err != nil {
					t.Fatal(err)
				}
			}

			log, logs := observer.New(zap.WarnLevel)
			originalWait := credentialRetryWait
			t.Cleanup(func() { credentialRetryWait = originalWait })
			waits := 0
			credentialRetryWait = func(_ context.Context, delay time.Duration) error {
				waits++
				if delay != tc.wantWait {
					t.Fatalf("retry wait = %s, want %s", delay, tc.wantWait)
				}
				wantCalls := int32(0)
				if tc.firstStatus != 0 {
					wantCalls = 1
				}
				if calls := enrollmentCalls.Load(); calls != wantCalls {
					t.Fatalf("while waiting, requests = %d, want %d", calls, wantCalls)
				}
				if tc.firstStatus == 429 {
					if data, err := os.ReadFile(codePath); err != nil || string(data) != tc.code {
						t.Fatalf("rate limited code did not survive: %v", err)
					}
					return nil
				}
				if tc.firstStatus == 403 && !enrollCodeRejected() {
					t.Fatal("the definitively rejected code was not marked")
				}
				if _, err := os.Stat(codePath); !os.IsNotExist(err) {
					t.Fatalf("installer code should be absent while waiting: %v", err)
				}
				hint, err := os.ReadFile(deviceAuthFilePath())
				if err != nil || !strings.Contains(string(hint), tc.hint) || !strings.Contains(string(hint), "Add computer") {
					t.Fatalf("missing bilingual next step: %s (%v)", hint, err)
				}
				if waits == 3 {
					writeCode(recovered)
				}
				return nil
			}
			err := ensureCredentialsWithRetry(t.Context(), cfg, zap.New(log))
			if tc.removed && tc.code == "" {
				if !errors.Is(err, errMachineRemovedLocal) || enrollmentCalls.Load() != 0 || identityCalls.Load() != 0 {
					t.Fatalf("removed machine attempted to re-enroll: %v", err)
				}
				return
			}
			if err != nil || cfg.Token != "recovered-token" || cfg.MachineID != "m_fixture" {
				t.Fatalf("did not connect using the replacement: %v", err)
			}
			wantCalls := int32(1)
			if tc.firstStatus != 0 {
				wantCalls++
			}
			if got := enrollmentCalls.Load(); got != wantCalls {
				t.Fatalf("enrollment requests = %d, want %d", got, wantCalls)
			}
			wantIdentityCalls := int32(0)
			if tc.saved && !tc.removed {
				wantIdentityCalls = 1
			}
			if got := identityCalls.Load(); got != wantIdentityCalls {
				t.Fatalf("identity requests = %d, want %d", got, wantIdentityCalls)
			}
			if tc.hint != "" && (waits != 3 || logs.FilterMessageSnippet(tc.hint).Len() != 1) {
				t.Fatal("expected one actionable log while waiting for a new code")
			}
			if removedMarkerExists() || enrollCodeRejected() || enrollmentCodePresent() {
				t.Fatal("successful enrollment left a marker or a used code")
			}
		})
	}
}
