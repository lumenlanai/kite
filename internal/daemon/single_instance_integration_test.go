//go:build linux

package daemon

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gorilla/websocket"
)

func init() {
	if os.Getenv("KITE_SI_D_CHILD") == "1" {
		os.Args = []string{"kite-daemon"}
		Run(Options{Version: "dev"})
		os.Exit(0)
	}
}

func TestTwoDaemonsOnlyOneRelayConnection(t *testing.T) {
	var connections atomic.Int32
	connected := make(chan struct{}, 2)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		ws, err := (&websocket.Upgrader{}).Upgrade(w, r, nil)
		if err != nil {
			return
		}
		defer ws.Close()
		connections.Add(1)
		connected <- struct{}{}
		for {
			if _, _, err = ws.ReadMessage(); err != nil {
				return
			}
		}
	}))
	defer server.Close()
	dir := t.TempDir()
	tmp := filepath.Join(dir, "scratch")
	if err := os.MkdirAll(tmp, 0700); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	env := []string{
		"HOME=" + dir, "TMPDIR=" + tmp, "XDG_CACHE_HOME=" + filepath.Join(dir, "cache"),
		"XDG_CONFIG_HOME=" + filepath.Join(dir, "config"), "PATH=" + os.Getenv("PATH"),
		"KITE_SI_D_CHILD=1",
		"KITE_DAEMON_CONF_FILE=" + filepath.Join(dir, "daemon.env"),
		"KITE_DAEMON_RELAY_URL=ws" + strings.TrimPrefix(server.URL, "http"),
		"KITE_DAEMON_TOKEN=isolated-test-token", "KITE_DAEMON_MACHINE_ID=isolated-machine",
	}
	binary := os.Getenv("KITE_SI_D_BINARY")
	if binary == "" {
		binary = os.Args[0]
	}
	first := exec.CommandContext(ctx, binary)
	first.Env = env
	var firstOutput bytes.Buffer
	first.Stdout = &firstOutput
	first.Stderr = &firstOutput
	if err := first.Start(); err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- first.Wait() }()
	defer func() { _ = first.Process.Kill() }()
	select {
	case <-connected:
	case err := <-done:
		t.Fatalf("first daemon exited: %v\n%s", err, firstOutput.String())
	case <-ctx.Done():
		_ = first.Process.Kill()
		<-done
		t.Fatalf("first daemon did not connect:\n%s", firstOutput.String())
	}
	second := exec.CommandContext(ctx, binary)
	second.Env = append(append([]string{}, env...),
		"XDG_CACHE_HOME="+filepath.Join(dir, "other-cache"),
		"KITE_DAEMON_CONF_FILE="+filepath.Join(dir, "other-config", "daemon.env"))
	if output, err := second.CombinedOutput(); err == nil {
		t.Fatalf("second daemon succeeded: %s", output)
	}
	if got := connections.Load(); got != 1 {
		t.Fatalf("relay connections = %d", got)
	}
}
