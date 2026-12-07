package daemon

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"runtime"
	"testing"

	"github.com/kardianos/service"
)

type enrollmentServiceFixture struct {
	service.Service
	stop  func() error
	start func() error
	steps []string
}

func (s *enrollmentServiceFixture) Stop() error {
	s.steps = append(s.steps, "stop")
	return s.stop()
}

func (s *enrollmentServiceFixture) Uninstall() error {
	s.steps = append(s.steps, "uninstall")
	return nil
}

func (s *enrollmentServiceFixture) Install() error {
	s.steps = append(s.steps, "install")
	return nil
}

func (s *enrollmentServiceFixture) Start() error {
	s.steps = append(s.steps, "start")
	return s.start()
}

func TestServiceInstallActivatesFreshCodeAfterStopping(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("PowerShell installer has its own service entry point")
	}
	dir := t.TempDir()
	t.Setenv(daemonEditionEnv, "solo")
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "daemon.env"))
	t.Setenv("KITE_DAEMON_FINGERPRINT", "fixture")
	t.Setenv("KITE_DAEMON_CRED_STORE", "file")
	t.Setenv("KITE_DAEMON_TOKEN_FILE_FALLBACK", "1")
	t.Setenv("KITE_DAEMON_TOKEN", "")
	t.Setenv("KITE_DAEMON_MACHINE_ID", "")
	relay := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != "/v1/daemon/identity" ||
			r.Header.Get("Authorization") != "Bearer stale-token" {
			t.Errorf("unexpected relay identity request: %s %s", r.Method, r.URL.Path)
		}
		w.WriteHeader(http.StatusUnauthorized)
	}))
	defer relay.Close()
	t.Setenv("KITE_DAEMON_RELAY_URL", "ws"+relay.URL[len("http"):]+"/v1/daemon/connect")
	cfg, err := LoadConfig()
	if err != nil {
		t.Fatal(err)
	}
	store := newKeyringStore(cfg)
	if err := store.SaveToken("stale-token"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveMachineID("m_fixture"); err != nil {
		t.Fatal(err)
	}
	if err := store.SaveRefreshToken("stale-refresh"); err != nil {
		t.Fatal(err)
	}
	if ok, _, err := statusIdentity(cfg); !ok || err != nil {
		t.Fatalf("fixture should look enrolled to a local-only status check: %v", err)
	}
	if ok, _, err := installationIdentity(t.Context(), cfg, true); ok || err != nil {
		t.Fatalf("relay denied the token but installer kept it: enrolled=%v err=%v", ok, err)
	}
	if err := writeRemovedMarker("m_fixture"); err != nil {
		t.Fatal(err)
	}
	staged := filepath.Join(dir, ".enroll-code.staged")
	if err := os.WriteFile(staged, []byte("fresh-code"), 0o600); err != nil {
		t.Fatal(err)
	}
	svc := &enrollmentServiceFixture{
		stop: func() error {
			if enrollmentCodePresent() {
				t.Error("running daemon could see the new code before stopping")
			}
			return nil
		},
		start: func() error {
			code, err := os.ReadFile(enrollmentCodeFilePath())
			if err != nil || string(code) != "fresh-code" {
				t.Errorf("new daemon did not get the fresh code: %v", err)
			}
			if removedMarkerExists() {
				t.Error("removed marker was not cleared before starting the new daemon")
			}
			if _, err := store.LoadToken(); !errors.Is(err, errKeyringEmpty) {
				t.Errorf("old token remained after re-enrollment: %v", err)
			}
			if _, err := store.LoadRefreshToken(); !errors.Is(err, errKeyringEmpty) {
				t.Errorf("old refresh token remained after re-enrollment: %v", err)
			}
			return nil
		},
	}
	previousService, previousLinger := newDaemonService, enableLingerAfterInstall
	t.Cleanup(func() { newDaemonService, enableLingerAfterInstall = previousService, previousLinger })
	newDaemonService = func(service.Interface, *service.Config) (service.Service, error) { return svc, nil }
	enableLingerAfterInstall = func() {}
	if exit := runServiceCommand([]string{"install", "--enroll-code-file", staged}); exit != 0 {
		t.Fatalf("service install exit = %d", exit)
	}
	if want := []string{"stop", "uninstall", "install", "start"}; !reflect.DeepEqual(svc.steps, want) {
		t.Fatalf("service steps = %v, want %v", svc.steps, want)
	}
}
