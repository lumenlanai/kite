//go:build !windows

package daemon

import (
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/wire"
)

// 云鸢装的 OpenCode 没有配置里的 bin 路径；无人值守运行仍要按实际起的那个版本拼参数。
func TestManagedOpencodeRunsUnattendedByItsOwnVersion(t *testing.T) {
	useRealOpencodeProbe(t)
	ws := t.TempDir()
	// PATH 与用户目录里都没有 opencode，只有受管目录里这一份。
	t.Setenv("HOME", t.TempDir())
	t.Setenv("PATH", "/usr/bin:/bin")
	seen := filepath.Join(ws, "argv.txt")
	// 2.x 的行为：版本带 "opencode v" 前缀、帮助里有 --standalone、run 不认 --dir。
	script := []byte(`#!/bin/sh
case "$1" in
--version) echo "opencode v2.2.6"; exit 0 ;;
--help) echo "  --standalone  Run a private server"; exit 0 ;;
esac
echo "$*" >> "` + seen + `"
case " $* " in *" --dir "*) echo "Unrecognized flag: --dir in command opencode run" >&2; exit 1 ;; esac
echo '{"type":"text","part":{"type":"text","text":"done"}}'
`)
	data := runtimeTestTar(t, []runtimeTarFile{{"opencode", script, 0, 0o755}})
	archive := filepath.Join(t.TempDir(), "opencode.tar.gz")
	if err := os.WriteFile(archive, data, 0o600); err != nil {
		t.Fatal(err)
	}
	lock := installLock(t, "opencode.tar.gz", runtimeTestDigest(data), int64(len(data)), "2.2.6")
	platform := runtimePlatform(runtime.GOOS, runtime.GOARCH)
	lock.Vendor, lock.Source, lock.Entry = "opencode", "mirror:opencode/2.2.6/", map[string]string{platform: "opencode"}
	lock.Kind = agents.KindArchive
	r := newFakeVendorRuntime(t, lock)
	r.download = &fakeDownloader{file: archive}
	if err := r.install(t.Context(), "install", "user", false); err != nil {
		t.Fatal(err)
	}

	l := newRemoteTestLink(&Config{Workspace: ws, AllowShell: true})
	resp := l.runRemoteAgent(wire.RemoteAgentRequest{ReqID: "r-managed", Agent: "opencode", Prompt: "hi",
		PermissionMode: headlessPermissionWorkspaceWrite})
	if resp.Status != wire.RemoteStatusOK {
		t.Fatalf("delegated run status=%q error=%q", resp.Status, resp.Error)
	}
	if !(daemonPluginHost{l}).RunHeadless(t.Context(), daemonext.HeadlessCall{Vendor: "opencode", Prompt: "hi", Dir: ws, Timeout: 10 * time.Second}) {
		t.Fatal("plugin run failed")
	}
	hello, err := prepareOpenCodeSayHi(t.TempDir(), l.cfg.AgentSpecFor("opencode"))
	if err != nil || !strings.HasPrefix(hello.bin, r.root) || !strings.Contains(strings.Join(hello.args, " "), "--standalone") {
		t.Fatalf("say hi = %q %q, %v", hello.bin, hello.args, err)
	}
	argv, err := os.ReadFile(seen)
	if err != nil || strings.Count(string(argv), "run --standalone") != 2 {
		t.Fatalf("argv = %q, %v", argv, err)
	}
}
