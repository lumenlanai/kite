//go:build linux && si_compat

package daemon

import (
	"bufio"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func TestLegacyDaemonCompatibility(t *testing.T) {
	oldBinary, newBinary := os.Getenv("KITE_SI_D_OLD_BINARY"), os.Getenv("KITE_SI_D_BINARY")
	if oldBinary == "" || newBinary == "" {
		t.Fatal("both isolated daemon binaries are required")
	}
	for _, tc := range []struct {
		name               string
		firstOld, sameConf bool
	}{
		{"old_conf_new", true, true}, {"old_identity_new", true, false},
		{"new_conf_old", false, true}, {"new_identity_old", false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			scratch := filepath.Join(dir, "scratch")
			if err := os.MkdirAll(scratch, 0700); err != nil {
				t.Fatal(err)
			}
			connections := make(chan struct{}, 4)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
				if err != nil {
					return
				}
				defer ws.Close()
				connections <- struct{}{}
				for {
					if _, _, err = ws.ReadMessage(); err != nil {
						return
					}
				}
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
			defer cancel()
			env := func(conf string) []string {
				return []string{
					"HOME=" + dir, "TMPDIR=" + scratch, "PATH=" + os.Getenv("PATH"),
					"XDG_CACHE_HOME=" + filepath.Join(dir, "cache"), "XDG_CONFIG_HOME=" + filepath.Join(dir, "config"),
					"KITE_DAEMON_CONF_FILE=" + conf, "KITE_DAEMON_RELAY_URL=ws" + strings.TrimPrefix(server.URL, "http"),
					"KITE_DAEMON_TOKEN=isolated-fixture", "KITE_DAEMON_MACHINE_ID=isolated-machine",
				}
			}
			firstBin, secondBin := newBinary, oldBinary
			if tc.firstOld {
				firstBin, secondBin = oldBinary, newBinary
			}
			conf := filepath.Join(dir, "a", "daemon.env")
			first := exec.CommandContext(ctx, firstBin)
			first.Env = env(conf)
			if err := first.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = first.Process.Kill(); _ = first.Wait() }()
			select {
			case <-connections:
			case <-ctx.Done():
				t.Fatal("first daemon did not connect")
			}
			if !tc.sameConf {
				conf = filepath.Join(dir, "b", "daemon.env")
			}
			second := exec.CommandContext(ctx, secondBin)
			second.Env = env(conf)
			stderr, err := second.StderrPipe()
			if err != nil {
				t.Fatal(err)
			}
			if err = second.Start(); err != nil {
				t.Fatal(err)
			}
			defer func() { _ = second.Process.Kill(); _ = second.Wait() }()
			blocked := make(chan struct{}, 1)
			go func() {
				scanner := bufio.NewScanner(stderr)
				for scanner.Scan() {
					line := scanner.Text()
					if strings.Contains(line, "锁被占") || strings.Contains(line, "等待之前运行") || strings.Contains(line, "云鸢已在运行") {
						blocked <- struct{}{}
						return
					}
				}
			}()
			select {
			case <-blocked:
			case <-connections:
				t.Fatal("second daemon connected")
			case <-ctx.Done():
				t.Fatal("second daemon did not report lock contention")
			}
			select {
			case <-connections:
				t.Fatal("second daemon connected after contention")
			default:
			}
		})
	}
}
