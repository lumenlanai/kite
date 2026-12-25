package daemon

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"
)

const (
	testIsolationPrefix = "kite-daemon-conf-isolate-"
	testIsolationMaxAge = 24 * time.Hour
)

// TestMain 包级 conf 隔离兜底：LoadConfig 未设 KITE_DAEMON_CONF_FILE 时回落
// defaultConfFile()（开发机真实 ~/.config/kite/daemon.env 等）——迁移逻辑落地后 LoadConfig 具备
// **写**该文件的能力，测试进程绝不能碰开发者真实配置（本包首跑曾真实改写过开发机 conf，教训）。
// 这里统一指到不存在的临时路径；单个测试仍可 t.Setenv 覆盖指向自己的临时 conf。
// 注意：显式 `t.Setenv(k, ""); os.Unsetenv(k)` 会绕开本兜底重新露出真实文件——LoadConfig 相关
// 测试一律改为指向 TempDir 下不存在的路径，别 unset。
func TestMain(m *testing.M) {
	if len(os.Args) > 1 && os.Args[1] == "watch-exec" { // 托管观察的垫片：测试二进制自己充当 kite-daemon
		os.Exit(runWatchExec(os.Args[2:]))
	}
	if len(os.Args) == 2 && os.Args[1] == "usage" && os.Getenv("KITE_ACP_FAKE_ENTRY") == "main" {
		data, err := os.ReadFile(os.Getenv("KITE_ACP_FAKE_USAGE"))
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		_, _ = os.Stdout.Write(data)
		code, _ := strconv.Atoi(os.Getenv("KITE_ACP_FAKE_USAGE_RC"))
		os.Exit(code)
	}
	if mode := os.Getenv("KITE_ACP_FAKE_MODE"); mode != "" && os.Getenv("KITE_ACP_FAKE_ENTRY") == "main" {
		if slices.Contains(os.Args[1:], "--version") {
			version := os.Getenv("KITE_ACP_FAKE_VERSION")
			if version == "" {
				version = "1.5.25"
			}
			fmt.Println(version)
		} else {
			runACPPeerFixture(context.Background(), mode)
		}
		os.Exit(0)
	}
	if capture := os.Getenv("KITE_DSH_KEY_FAKE"); capture != "" { // 保存钥匙用例的假 DSH
		dshKeyFake(capture)
		os.Exit(0)
	}
	// The opt-in real-CLI gate can use this test process as its local bridge.
	// Re-exec just the production stdio bridge, never daemon main/service.
	if os.Getenv("KITE_REAL_CLI_TEST") == "1" {
		if os.Getenv("KITE_REAL_CLI_HOST_CONF_FILE") == "" {
			hostConf := os.Getenv("KITE_DAEMON_CONF_FILE")
			if hostConf == "" {
				hostConf = defaultConfFile()
			}
			_ = os.Setenv("KITE_REAL_CLI_HOST_CONF_FILE", hostConf)
		}
		if len(os.Args) > 1 && os.Args[1] == "statusline-tap" {
			os.Exit(runStatuslineTap(os.Args[2:]))
		}
		if len(os.Args) > 1 && os.Args[1] == "tui-event" {
			os.Exit(runTUIEvent(os.Args[2:]))
		}
		if len(os.Args) > 1 && os.Args[1] == "mcp-stdio" {
			if root := os.Getenv("KITE_REAL_CLI_ISOLATED_ROOT"); root != "" {
				conf := os.Getenv("KITE_DAEMON_CONF_FILE")
				if !filepath.IsAbs(conf) || !underDir(conf, root) || filepath.Clean(conf) == filepath.Clean(os.Getenv("KITE_REAL_CLI_HOST_CONF_FILE")) {
					fmt.Fprintln(os.Stderr, "real CLI bridge configuration is not isolated")
					os.Exit(1)
				}
			}
			os.Exit(runMCPStdio(os.Args[2:]))
		}
		if self, err := os.Executable(); err == nil {
			if os.Getenv("KITE_REAL_CLI_DAEMON_BIN") == "" {
				_ = os.Setenv("KITE_REAL_CLI_DAEMON_BIN", self)
			}
			if os.Getenv("KITE_PREBUILT_DAEMON") == "" {
				_ = os.Setenv("KITE_PREBUILT_DAEMON", self)
			}
		}
	}
	if codexLiveBridgeMain() {
		return
	}
	if readinessFakeVersion() {
		os.Exit(0)
	}
	if readinessFakeACP() {
		os.Exit(0)
	}
	if readinessFakeLocalBalance() {
		os.Exit(0)
	}
	if p1bRelayFakeCLIHelp() {
		os.Exit(0)
	}
	if taskTmp := os.Getenv("KITE_QM_TMPDIR"); taskTmp != "" {
		if !filepath.IsAbs(taskTmp) {
			fmt.Fprintln(os.Stderr, "KITE_QM_TMPDIR must be absolute")
			os.Exit(1)
		}
		_ = os.Setenv("TMPDIR", taskTmp)
		_ = os.Setenv("GOTMPDIR", taskTmp)
	}
	if version := os.Getenv("KITE_TEST_MANAGED_RUNTIME_VERSION"); version != "" {
		fmt.Println(version)
		os.Exit(0)
	}
	// 上一轮 go test 若被 kill，defer/cleanup 都不会执行，隔离目录会永久留在 /tmp。
	// 只清当前用户、同前缀且超过一天的真实目录；新鲜目录、他人目录、符号链接均不碰。
	// The relay fixture launches several short-lived copies of this binary.
	// Its parent owns cleanup; repeating the shared temp-root history scan in
	// each CLI probe/ACP child makes unrelated directory load part of startup.
	// Every child still receives the config isolation below.
	if os.Getenv("KITE_P1B_RELAY_START_HELPER") != "1" {
		cleanupStaleDaemonTestDirs(os.TempDir(), time.Now(), testIsolationMaxAge)
	}
	dir, err := os.MkdirTemp("", testIsolationPrefix+"*")
	if err == nil {
		isolateConfFile(dir)
	}
	code := m.Run()
	if dir != "" {
		_ = os.RemoveAll(dir)
	}
	os.Exit(code)
}

// isolateConfFile 把继承来的真实配置路径隔离进临时目录。在常驻 daemon 起的智能体会话里跑测试时，进程 env 已带着真实
// 的 KITE_DAEMON_CONF_FILE；只在它为空时才隔离，会让测试写进真实配置目录的 tui-sessions.json /
// event-outbox.json，常驻 daemon 重启后据此把测试起的会话（连同真 codex 进程）当成待恢复会话拉起来。
// 例外：路径已经在临时目录里（测试自己为子进程指定的隔离目录，如重启用例重新执行测试二进制）就保留，不覆盖它。
func isolateConfFile(dir string) {
	if cur := os.Getenv("KITE_DAEMON_CONF_FILE"); cur != "" && underDir(cur, os.TempDir()) {
		return
	}
	_ = os.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(dir, "nonexistent.env"))
}

func underDir(path, dir string) bool {
	rel, err := filepath.Rel(dir, path)
	return err == nil && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func cleanupStaleDaemonTestDirs(root string, now time.Time, maxAge time.Duration) {
	owner, ok := currentTestOwnerID(root)
	if !ok {
		return
	}
	entries, err := os.ReadDir(root)
	if err != nil {
		return
	}
	cutoff := now.Add(-maxAge)
	for _, entry := range entries {
		if !strings.HasPrefix(entry.Name(), testIsolationPrefix) || entry.Type()&os.ModeSymlink != 0 {
			continue
		}
		path := filepath.Join(root, entry.Name())
		info, statErr := os.Lstat(path)
		if statErr != nil || !info.IsDir() || !info.ModTime().Before(cutoff) {
			continue
		}
		candidateOwner, ownerOK := testFileOwnerID(info)
		if !ownerOK || candidateOwner != owner {
			continue
		}
		_ = os.RemoveAll(path)
	}
}

// 用本进程刚创建的目录反推出当前用户的文件 owner id，避免依赖仅 Unix 存在的 os.Getuid，
// 让 TestMain 在 Windows 也能编译；FileInfo.Sys 没有 Uid 的平台直接安全跳过清理。
func currentTestOwnerID(root string) (uint64, bool) {
	probe, err := os.MkdirTemp(root, testIsolationPrefix+"owner-probe-*")
	if err != nil {
		return 0, false
	}
	defer os.RemoveAll(probe)
	info, err := os.Lstat(probe)
	if err != nil {
		return 0, false
	}
	return testFileOwnerID(info)
}

func testFileOwnerID(info os.FileInfo) (uint64, bool) {
	value := reflect.ValueOf(info.Sys())
	if !value.IsValid() {
		return 0, false
	}
	if value.Kind() == reflect.Pointer {
		if value.IsNil() {
			return 0, false
		}
		value = value.Elem()
	}
	if value.Kind() != reflect.Struct {
		return 0, false
	}
	uid := value.FieldByName("Uid")
	if !uid.IsValid() || !uid.CanUint() {
		return 0, false
	}
	return uid.Uint(), true
}
