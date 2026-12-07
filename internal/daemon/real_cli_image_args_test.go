package daemon

import (
	"context"
	"encoding/base64"
	"os"
	"os/exec"
	"strings"
	"testing"
	"time"
)

// 真机门：这两家的读图写法必须真的被那家 CLI 接受。
//
// 桩进程与没装 CLI 的 CI 都证明不了 argv 正确——2026-08-19 那次断链正是三门全绿、功能全断。
//
//	KITE_REAL_CLI_TEST=1 go test ./apps/kite-daemon/ -run TestRealCLIImageArgs -v
func TestRealCLIImageArgsAreAccepted(t *testing.T) {
	requireRealCLI(t)
	shot := writeTestPNG(t)
	cases := []struct {
		vendor string
		bin    string
	}{
		{vendor: "claude-code", bin: "claude"},
		{vendor: "codex", bin: "codex"},
	}
	for _, tc := range cases {
		t.Run(tc.vendor, func(t *testing.T) {
			resolved, ok := resolveAgentBin(tc.bin)
			if !ok {
				t.Skipf("本机没有 %s，跳过——不猜它的形态", tc.bin)
			}
			prompt := "只回答一个字：好" + headlessImagePromptSuffix(tc.vendor, []string{shot})
			argv, ok := remoteAgentArgv(tc.vendor, prompt)
			if !ok {
				t.Fatalf("%s 没有已登记的一次性入口", tc.vendor)
			}
			permissionArgs, permissionEnv, permissionOK := headlessPermissionArgs(
				tc.vendor, headlessPermissionReadOnly,
			)
			if !permissionOK {
				t.Skipf("%s 没有已核实的只读写法", tc.vendor)
			}
			argv = append(permissionArgs, argv...)
			argv, applied := applyHeadlessImageArgs(tc.vendor, argv, []string{shot})
			if !applied {
				t.Fatalf("%s 的读图写法没登记", tc.vendor)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, resolved, argv...)
			cmd.Env = append(os.Environ(), permissionEnv...)
			cmd.Dir = t.TempDir()
			out, err := cmd.CombinedOutput()
			text := strings.ToLower(string(out))
			t.Logf("argv=%v\nexit=%v\nout=%s", argv, err, truncateForLog(string(out)))

			// 唯一的判据：不是因为「不认识这个参数 / 没拿到 prompt」死的。
			for _, marker := range []string{
				"unknown option", "unknown flag", "unrecognized option",
				"invalid value", "unexpected argument", "error: option",
				"no prompt provided", // codex 的 -i 吞掉 prompt 时就是这句
			} {
				if strings.Contains(text, marker) {
					t.Fatalf("🔴 %s 拒了带图的调用（%s）：%s", tc.vendor, marker,
						truncateForLog(string(out)))
				}
			}
			if err != nil && ctx.Err() == nil {
				t.Skipf("%s 这次没跑成，但不是参数被拒：%v", tc.vendor, err)
			}
		})
	}
}

// writeTestPNG 落一张最小的合法 PNG：这条门验的是参数形态，不是图的内容。
func writeTestPNG(t *testing.T) string {
	t.Helper()
	// 1×1 透明 PNG。
	const pngBase64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVR42mNkYAAAAAYAAjCB0C8AAAAASUVORK5CYII="
	data, err := decodeBase64(pngBase64)
	if err != nil {
		t.Fatalf("测试图解不开：%v", err)
	}
	path := t.TempDir() + "/shot.png"
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatalf("测试图写不下去：%v", err)
	}
	return path
}

func decodeBase64(s string) ([]byte, error) {
	return base64.StdEncoding.DecodeString(s)
}
