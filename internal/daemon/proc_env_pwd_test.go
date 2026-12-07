//go:build !windows

package daemon

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/wire"
)

// 无人值守调用：子进程看到的 $PWD 必须是派给它的工作目录。
// 修前：PWD 沿用 daemon 自己的（这里用 t.Setenv 造一个别处），OpenCode 2.x 据此在别人的目录里动手。
func TestRemoteAgentChildPWDIsRunDir(t *testing.T) {
	ws := t.TempDir()
	runDir := filepath.Join(ws, "task")
	if err := os.MkdirAll(runDir, 0o755); err != nil {
		t.Fatal(err)
	}
	elsewhere := t.TempDir()
	t.Setenv("PWD", elsewhere)
	pwdFile := filepath.Join(ws, "pwd.txt")
	fake := filepath.Join(ws, "fakeclaude.sh")
	script := "#!/bin/sh\nprintf '%s\\n%s\\n' \"$PWD\" \"$(pwd -P)\" > " + pwdFile + "\necho '{\"type\":\"result\",\"result\":\"ok\"}'\n"
	if err := os.WriteFile(fake, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	l := newRemoteTestLink(&Config{Workspace: ws, MachineID: "m-target", AgentBins: map[string]AgentSpec{"claude-code": {Bin: fake}}})
	resp := l.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-pwd", Agent: "claude", Prompt: "hi", Workdir: runDir})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("Status=%q Error=%q", resp.Status, resp.Error)
	}
	raw, err := os.ReadFile(pwdFile)
	if err != nil {
		t.Fatal(err)
	}
	lines := strings.Split(strings.TrimSpace(string(raw)), "\n")
	real, _ := filepath.EvalSymlinks(runDir)
	if len(lines) != 2 || lines[1] != real {
		t.Fatalf("子进程真实 cwd 应是工作目录 %q：%q", real, lines)
	}
	// macOS 的临时目录在 /var（→ /private/var）下，daemon 解析工作目录后 PWD 可能是解析后的路径：按真实路径比。
	if got, _ := filepath.EvalSymlinks(lines[0]); got != real {
		t.Fatalf("子进程的 PWD 指向 %q，应是工作目录 %q（不得沿用 daemon 的 %q）", lines[0], runDir, elsewhere)
	}
	t.Run("codex image rpc env", func(t *testing.T) {
		t.Setenv("OPENAI_API_KEY", "nonfunctional-env-fixture")
		t.Setenv("CODEX_API_KEY", "nonfunctional-env-fixture")
		stop := errors.New("captured child process configuration")
		link := &RelayLink{cfg: &Config{}}
		link.codexImageOpen = func(_ context.Context, _ string, args []string, _ string, env []string) (quotaTransport, error) {
			if len(args) != 2 || args[0] != "app-server" {
				t.Fatal(args)
			}
			for _, value := range env {
				if strings.HasPrefix(value, "OPENAI_API_KEY=") || strings.HasPrefix(value, "CODEX_API_KEY=") {
					t.Fatal("API key reached process")
				}
			}
			return nil, stop
		}
		if _, err := (daemonPluginHost{link}).OpenCodexImageRPC(t.Context(), runDir); !errors.Is(err, stop) {
			t.Fatalf("did not capture child process configuration: %v", err)
		}
	})
}

func TestEnvWithPWDReplacesInherited(t *testing.T) {
	got := envWithPWD([]string{"A=1", "PWD=/daemon/start", "B=2"}, "/work/dir")
	n := 0
	for _, e := range got {
		if strings.HasPrefix(e, "PWD=") {
			n++
			if e != "PWD=/work/dir" {
				t.Fatalf("PWD 没换成工作目录：%q", e)
			}
		}
	}
	if n != 1 {
		t.Fatalf("PWD 应恰好一条：%q", got)
	}
	if same := envWithPWD([]string{"PWD=/x"}, ""); len(same) != 1 || same[0] != "PWD=/x" {
		t.Fatalf("没有工作目录时不动：%q", same)
	}
}
