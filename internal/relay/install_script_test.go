package relay

import (
	"bytes"
	"cmp"
	"crypto/ed25519"
	"crypto/sha256"
	"crypto/x509"
	"encoding/pem"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"
	"unicode"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/lib/release"
)

func TestInstallScriptSpeaksDeploymentLocale(t *testing.T) {
	t.Setenv("KITE_RELAY_DEFAULT_LOCALE", "en")
	cfg, err := LoadConfig(ext.Edition{Name: "solo"})
	if err != nil {
		t.Fatal(err)
	}
	a, engine := newEnrollApp()
	a.cfg.DefaultLocale = cfg.DefaultLocale
	seedInstallRelease(t, a, "", false, false, 1)
	for _, platform := range []struct{ path, asset string }{
		{"/install", "install.sh"},
		{"/install.ps1", "install.ps1"},
	} {
		for _, tc := range []struct {
			query, domain string
			chinese       bool
		}{
			{"", "www.codebuddy.ai", false},
			{"?lang=en", "www.codebuddy.ai", false},
			{"?lang=zh", "www.codebuddy.cn", true},
			{"?lang=fr", "www.codebuddy.ai", false},
		} {
			req := httptest.NewRequest(http.MethodGet, platform.path+tc.query, nil)
			resp := httptest.NewRecorder()
			engine.ServeHTTP(resp, req)
			body := resp.Body.String()
			if resp.Code != http.StatusOK || strings.ContainsFunc(body, func(r rune) bool { return unicode.Is(unicode.Han, r) }) != tc.chinese ||
				!strings.Contains(body, "https://"+tc.domain+"/cli/"+platform.asset) {
				t.Fatalf("%s%s failed locale contract (HTTP %d)", platform.path, tc.query, resp.Code)
			}
		}
	}
	for _, tc := range []struct {
		locale  string
		notices []string
	}{
		{"en", []string{"Your membership expired", "needs a valid license", "has reached its computer limit"}},
		{"zh", []string{"会员已到期", "还没有有效授权", "账号电脑名额已满"}},
	} {
		a.cfg.DefaultLocale = tc.locale
		for _, windows := range []bool{false, true} {
			var script bytes.Buffer
			if err := a.Containers().WriteInstallScript(&script, ext.InstallParams{EnrollCode: strings.Repeat("A", 43)}, windows); err != nil {
				t.Fatal(err)
			}
			for _, notice := range tc.notices {
				if !strings.Contains(script.String(), notice) {
					t.Errorf("enrollment script (Windows=%t, locale=%s) does not render %q", windows, tc.locale, notice)
				}
			}
		}
	}
}

func TestInstallScriptStopsBeforeSwitchingSite(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses the Linux user service layout")
	}
	home := t.TempDir()
	conf := filepath.Join(home, ".config", "kite")
	unitDir := filepath.Join(home, ".config", "systemd", "user")
	bin := t.TempDir()
	for _, dir := range []string{conf, unitDir} {
		if err := os.MkdirAll(dir, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	unit := filepath.Join(unitDir, "kite-daemon.service")
	record := filepath.Join(home, "curl-called")
	for path, data := range map[string]string{
		filepath.Join(conf, "daemon.env"): "KITE_DAEMON_RELAY_URL=wss://other.example/v1/daemon/connect\n",
		unit:                              "",
		filepath.Join(bin, "curl"):        "#!/bin/sh\nprintf '%s\\n' \"$1\" >> \"$KITE_TEST_CURL_RECORD\"\nexit 22\n",
	} {
		if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
			t.Fatal(err)
		}
	}
	t.Setenv("HOME", home)
	t.Setenv("XDG_CONFIG_HOME", t.TempDir())
	t.Setenv("KITE_CONF_DIR", conf)
	t.Setenv("KITE_INSTALL_DIR", bin)
	t.Setenv("KITE_TEST_CURL_RECORD", record)
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	var script bytes.Buffer
	a := newTestApp()
	seedInstallRelease(t, a, "", false, false, 1)
	err := a.Containers().WriteInstallScript(&script, ext.InstallParams{
		RelayWS: "wss://here.example/v1/daemon/connect", DaemonReleaseBase: "https://release.example", EnrollCode: strings.Repeat("A", 43),
	}, false)
	if err != nil {
		t.Fatal(err)
	}
	for _, registered := range []bool{true, false} {
		if !registered {
			if err := os.Remove(unit); err != nil {
				t.Fatal(err)
			}
		}
		cmd := exec.Command("sh")
		cmd.Stdin = bytes.NewReader(script.Bytes())
		output, err := cmd.CombinedOutput()
		var status *exec.ExitError
		if !errors.As(err, &status) || status.ExitCode() != 1 {
			t.Fatalf("registered=%t: exit=%v, output=%s", registered, err, output)
		}
		_, called := os.Stat(record)
		if registered && (!errors.Is(called, os.ErrNotExist) || !bytes.Contains(output, []byte("已经接入了另一个云鸢站点")) || !bytes.Contains(output, []byte("kite-daemon logout"))) {
			t.Fatalf("expected to stop before downloading: %v %s", called, output)
		}
		if !registered && (called != nil || !bytes.Contains(output, []byte("下载程序："))) {
			t.Fatalf("expected to reach the download: %v %s", called, output)
		}
	}
}

func TestInstallCommandExplainsDownloadFailure(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	bin := t.TempDir()
	if err := os.WriteFile(filepath.Join(bin, "curl"), []byte("#!/bin/sh\nprintf '%s\\n' 'SSL certificate problem' >&2\nexit 60\n"), 0o700); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	for _, trust := range []bool{true, false} {
		command := ext.InstallCommands("https://relay.example/install", "https://relay.example/install.ps1", strings.Repeat("A", 43), trust).Unix
		output, err := exec.Command("sh", "-c", command).CombinedOutput()
		var status *exec.ExitError
		reason := bytes.Index(output, []byte("SSL certificate problem"))
		hint := bytes.Index(output, []byte("没能从 relay.example 下载安装程序。"))
		if !errors.As(err, &status) || status.ExitCode() != 1 || reason < 0 || hint <= reason || bytes.Contains(output, []byte("信任本服务器")) != trust {
			t.Fatalf("trust=%t: exit=%v, output=%s", trust, err, output)
		}
		if !trust && !bytes.Contains(output, []byte("确认这台电脑能打开 https://relay.example，再执行一次。")) {
			t.Fatalf("missing recovery hint: %s", output)
		}
	}
}

// seedInstallRelease serves one signed manifest that lists program's digest to the real release check.
// old leaves the launchers out, as releases before they were signed did; runs=0 leaves the check pending.
func seedInstallRelease(t *testing.T, a *App, program string, old, forged bool, runs int) {
	t.Helper()
	public, private, err := ed25519.GenerateKey(nil)
	if err != nil {
		t.Fatal(err)
	}
	manifest := release.Manifest{Version: cmp.Or(a.cfg.DaemonVersion, "v9.9.9"), Artifacts: map[string]string{}}
	for _, platform := range []string{"linux-amd64", "linux-arm64", "darwin-amd64", "darwin-arm64", "windows-amd64.exe", "windows-arm64.exe"} {
		manifest.Artifacts["kite-daemon-"+platform] = fmt.Sprintf("%x", sha256.Sum256([]byte(program)))
		if !old {
			manifest.Artifacts["kite-launcher-"+platform] = manifest.Artifacts["kite-daemon-"+platform]
		}
	}
	raw, err := manifest.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}
	signature := release.SignBytes(private, raw)
	if forged {
		signature[0] ^= 1
	}
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, ".sig") {
			_, _ = w.Write(signature)
		} else {
			_, _ = w.Write(raw)
		}
	}))
	t.Cleanup(server.Close)
	a.daemonRelease = newDaemonReleaseCheck(public, server.URL, daemonReleaseVersions(a.cfg), time.Now)
	a.daemonRelease.client.Transport = server.Client().Transport
	now := time.Now()
	a.daemonRelease.now = func() time.Time { now = now.Add(time.Minute); return now }
	for range runs {
		a.checkDaemonReleases(t.Context())
	}
}

// The rendered shell installer runs for real; only the download and sudo are stand-ins.
func TestInstallScriptVerifiesPrograms(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("requires sh")
	}
	const program = `#!/bin/sh
printf '%s\n' "$*" >> "$KITE_TEST_ROOT/registered"
[ "$1" != status ] || printf '%s\n' '{"enrolled":true}'
`
	for _, tc := range []struct {
		name, version, swapped, want string
		site                         string // whose public key the site configured
		old, forged, noKey, noTool   bool
		runs                         int
	}{
		{name: "pinned version", version: "v0.54.1", runs: 1},
		{name: "the site's own key", version: "v0.54.1", site: "signer", runs: 1},
		{name: "signed by another key than the site's", version: "v0.54.1", site: "other", want: "暂时无法确认", runs: 4},
		{name: "latest version when none is pinned", runs: 1},
		{name: "swapped daemon", swapped: "daemon", want: "与发布的不一致", runs: 1},
		{name: "swapped launcher", swapped: "launcher", want: "与发布的不一致", runs: 1},
		{name: "release without launchers", version: "v0.53.0", old: true, want: "版本太旧", runs: 1},
		{name: "bad signature", version: "v0.54.1", forged: true, want: "暂时无法确认", runs: 4},
		{name: "still checking", version: "v0.54.1", want: "过一分钟再运行同一条命令"},
		{name: "no release key", version: "v0.54.1", noKey: true, want: "暂时无法确认"},
		{name: "no verified latest", forged: true, want: "暂时无法确认", runs: 4},
		{name: "no checksum tool", noTool: true, want: "缺少核对下载文件的工具", runs: 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin, temp := filepath.Join(root, "stubs"), filepath.Join(root, "tmp")
			for _, dir := range []string{bin, temp} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			for name, data := range map[string]string{
				"curl": `#!/bin/sh
printf '%s\n' "$2" >> "$KITE_TEST_ROOT/downloads"
cp "$KITE_TEST_ROOT/program" "$4"
case "$2" in */kite-"$KITE_TEST_SWAPPED"-*) echo '# swapped' >> "$4" ;; esac
`,
				"sudo":       "#!/bin/sh\n: >> \"$KITE_TEST_ROOT/elevated\"\nexec \"$@\"\n",
				"sleep":      "#!/bin/sh\nexit 0\n",
				"../program": program,
			} {
				if err := os.WriteFile(filepath.Join(bin, name), []byte(data), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			path := bin + string(os.PathListSeparator) + os.Getenv("PATH")
			if tc.noTool {
				uname, err := exec.LookPath("uname")
				if err != nil || os.Symlink(uname, filepath.Join(bin, "uname")) != nil {
					t.Fatal("cannot isolate PATH", err)
				}
				path = bin
			}
			a := newTestApp()
			a.cfg.DaemonVersion = tc.version
			seedInstallRelease(t, a, program, tc.old, tc.forged, tc.runs)
			if tc.noKey {
				a.daemonRelease = nil
			}
			if tc.site != "" {
				seeded, public := a.daemonRelease, a.daemonRelease.key
				if tc.site == "other" {
					public, _, _ = ed25519.GenerateKey(nil)
				}
				der, _ := x509.MarshalPKIXPublicKey(public)
				file := filepath.Join(root, "site.pub")
				if err := os.WriteFile(file, pem.EncodeToMemory(&pem.Block{Type: "PUBLIC KEY", Bytes: der}), 0o600); err != nil {
					t.Fatal(err)
				}
				t.Setenv("KITE_RELAY_INSTALL_PUBLIC_KEY_FILE", file)
				cfg, err := LoadConfig(ext.Edition{Name: "solo"})
				if err != nil {
					t.Fatal(err)
				}
				cfg.DaemonVersion = tc.version
				a = NewApp(cfg, zap.NewNop())
				if tc.site == "other" { // the built-in key still trusts the signer
					a.daemonRelease = seeded
				}
				a.installRelease.base, a.installRelease.client, a.installRelease.now = seeded.base, seeded.client, seeded.now
				for range tc.runs {
					a.checkDaemonReleases(t.Context())
				}
			}
			var script bytes.Buffer
			if err := a.Containers().WriteInstallScript(&script, ext.InstallParams{
				RelayWS: "wss://here.example/v1/daemon/connect", DaemonReleaseBase: "https://release.example", DaemonVersion: tc.version,
			}, false); err != nil {
				t.Fatal(err)
			}
			install, payload := filepath.Join(root, "install"), filepath.Join(root, "payload")
			cmd := exec.CommandContext(t.Context(), "sh")
			cmd.Stdin = &script
			cmd.Env = append(os.Environ(), "PATH="+path, "HOME="+root, "TMPDIR="+temp, "KITE_TEST_ROOT="+root, "KITE_TEST_SWAPPED="+tc.swapped,
				"KITE_INSTALL_DIR="+install, "KITE_DAEMON_PAYLOAD_DIR="+payload, "KITE_CONF_DIR="+filepath.Join(root, "conf"), "KITE_ENROLL_TICKET=")
			output, err := cmd.CombinedOutput()
			if left, readErr := os.ReadDir(temp); readErr != nil || len(left) != 0 {
				t.Fatalf("temporary files left: %v %v", left, readErr)
			}
			if tc.want != "" {
				if err == nil || !bytes.Contains(output, []byte(tc.want)) {
					t.Fatalf("installer must stop with %q: %v\n%s", tc.want, err, output)
				}
				for _, name := range []string{"install", "payload", "conf", "elevated", "registered"} {
					if _, err := os.Stat(filepath.Join(root, name)); !os.IsNotExist(err) {
						t.Errorf("stopped installer touched %s: %v", name, err)
					}
				}
				return
			}
			downloads, _ := os.ReadFile(filepath.Join(root, "downloads"))
			if err != nil || strings.Count(string(downloads), "/download/"+cmp.Or(tc.version, "v9.9.9")+"/") != 2 {
				t.Fatalf("installer: %v %s\n%s", err, downloads, output)
			}
			for _, installed := range []string{filepath.Join(install, "kite-launcher"), filepath.Join(payload, "kite-daemon")} {
				if data, err := os.ReadFile(installed); err != nil || string(data) != program {
					t.Errorf("%s: %v", installed, err)
				}
			}
		})
	}
	// A key file the relay cannot use stops it; the content never reaches the error.
	for _, content := range []string{"", "not a key", "-----BEGIN PRIVATE KEY-----\nc2VjcmV0\n-----END PRIVATE KEY-----\n"} {
		file := filepath.Join(t.TempDir(), "site.pub")
		if content != "" && os.WriteFile(file, []byte(content), 0o600) != nil {
			t.Fatal("cannot write the key file")
		}
		t.Setenv("KITE_RELAY_INSTALL_PUBLIC_KEY_FILE", file)
		if _, err := LoadConfig(ext.Edition{Name: "solo"}); err == nil || !strings.Contains(err.Error(), "KITE_RELAY_INSTALL_PUBLIC_KEY_FILE") || strings.Contains(err.Error(), "c2VjcmV0") {
			t.Errorf("key file %q: %v", content, err)
		}
	}
}

// The shell installer runs from its normal entry point with a fake download.
func TestInstallScriptReconcilesEnrollmentBeforeRestart(t *testing.T) {
	if runtime.GOOS != "linux" {
		t.Skip("uses the Linux user service layout")
	}
	const code = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopq"
	const curl = `#!/bin/sh
cp "$KITE_TEST_DAEMON" "$4"
`
	const daemon = `#!/bin/sh
set -eu
printf '%s\n' "$*" >> "$KITE_TEST_INSTALL_TRACE"
if [ "$1" = status ]; then
  if [ "${3-}" = --verify-relay ] && [ "${KITE_TEST_INSTALL_UNVERIFIED-}" = 1 ]; then
    printf '%s\n' '暂时连不上云鸢，先保留这台电脑原来的接入；若网页上它一直离线，网络恢复后再运行一次安装命令。' >&2
    exit 3
  fi
  if [ "${3-}" != --verify-relay ] && [ -n "${KITE_TEST_INSTALL_QUOTA-}" ]; then
    printf '{"enrolled":false,"enrollProblem":"machine_quota_exceeded","enrollLimit":{"max":%s,"current":20}}\n' "$KITE_TEST_INSTALL_QUOTA"
    exit 0
  fi
  if [ -f "$KITE_TEST_INSTALL_STATE" ] || [ "${3-}" != --verify-relay ] || [ "$KITE_TEST_INSTALL_VALID" = 1 ]; then
    printf '%s\n' '{"enrolled":true}'
  else
    printf '%s\n' '{"enrolled":false}'
  fi
elif [ "$1 $2" = 'service install' ]; then
  [ ! -f "$(dirname "$KITE_DAEMON_CONF_FILE")/enroll-code" ]
  if [ "${3-}" = --enroll-code-file ]; then
    [ "$(cat "$4")" = "$KITE_TEST_INSTALL_CODE" ]
    [ "$(stat -c %a "$4")" = 600 ]
    mv "$4" "$KITE_TEST_INSTALL_STATE"
  fi
else
  exit 42
fi
`
	for _, tc := range []struct {
		name, code, valid string
		wantVerify        bool
		wantRestart       bool
		unverified        bool
		quota             string
	}{
		{name: "upgrade preserves the running service", valid: "0"},
		{name: "valid credentials preserve the running service", code: code, valid: "1", wantVerify: true},
		{name: "stale local credentials activate the new code", code: code, valid: "0", wantVerify: true, wantRestart: true},
		{name: "unverifiable identity keeps the running service", code: code, valid: "0", wantVerify: true, unverified: true},
		{name: "computer limit exits with a quota notice", code: code, valid: "0", quota: "20"},
		{name: "inactive team license exits without a count", code: code, valid: "0", quota: "0"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			bin, conf := filepath.Join(root, "bin"), filepath.Join(root, "conf")
			for _, dir := range []string{bin, conf} {
				if err := os.Mkdir(dir, 0o700); err != nil {
					t.Fatal(err)
				}
			}
			trace, state := filepath.Join(root, "trace"), filepath.Join(root, "state")
			daemonPath := filepath.Join(root, "daemon-fixture")
			for path, data := range map[string]string{
				daemonPath: daemon, filepath.Join(bin, "curl"): curl,
				filepath.Join(bin, "sleep"): "#!/bin/sh\nexit 0\n",
			} {
				if err := os.WriteFile(path, []byte(data), 0o700); err != nil {
					t.Fatal(err)
				}
			}
			unverified := "0"
			if tc.unverified {
				unverified = "1"
			}
			for name, value := range map[string]string{
				"HOME": root, "XDG_CONFIG_HOME": root, "KITE_INSTALL_DIR": bin, "KITE_CONF_DIR": conf,
				"KITE_DAEMON_PAYLOAD_DIR": filepath.Join(root, "payload"),
				"KITE_ENROLL_TICKET":      "", "KITE_TEST_DAEMON": daemonPath, "KITE_TEST_INSTALL_TRACE": trace,
				"KITE_TEST_INSTALL_STATE": state, "KITE_TEST_INSTALL_VALID": tc.valid, "KITE_TEST_INSTALL_CODE": code,
				"KITE_TEST_INSTALL_UNVERIFIED": unverified,
				"KITE_TEST_INSTALL_QUOTA":      tc.quota,
				"PATH":                         bin + string(os.PathListSeparator) + os.Getenv("PATH"),
			} {
				t.Setenv(name, value)
			}
			var script bytes.Buffer
			a := newTestApp()
			seedInstallRelease(t, a, daemon, false, false, 1)
			err := a.Containers().WriteInstallScript(&script, ext.InstallParams{
				RelayWS: "wss://here.example/v1/daemon/connect", DaemonReleaseBase: "https://release.example", EnrollCode: tc.code,
			}, false)
			if err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "sh")
			cmd.Stdin = &script
			output, err := cmd.CombinedOutput()
			if tc.quota != "" {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 3 || bytes.Contains(output, []byte("已安装并启动")) {
					t.Fatalf("quota response: exit=%v\n%s", err, output)
				}
				if tc.quota == "20" && !bytes.Contains(output, []byte("20 / 20 台")) ||
					tc.quota == "0" && (!bytes.Contains(output, []byte("请管理员导入有效授权")) || bytes.Contains(output, []byte("/ 0"))) {
					t.Fatalf("quota notice mismatch: %s", output)
				}
				return
			}
			if tc.unverified {
				var exitErr *exec.ExitError
				if !errors.As(err, &exitErr) || exitErr.ExitCode() != 1 {
					t.Fatalf("installer must stop when verification is unavailable: exit=%v\n%s", err, output)
				}
				if !bytes.Contains(output, []byte("先保留这台电脑原来的接入")) {
					t.Fatalf("missing the human-readable notice: %s", output)
				}
				if _, err := os.Stat(state); !os.IsNotExist(err) {
					t.Fatalf("the new code must not be activated: %v", err)
				}
				if matches, _ := filepath.Glob(filepath.Join(conf, ".enroll-code.*")); len(matches) != 0 {
					t.Fatalf("installer wrote a code before verification: %v", matches)
				}
				data, readErr := os.ReadFile(trace)
				if readErr != nil {
					t.Fatal(readErr)
				}
				steps := strings.Split(strings.TrimSpace(string(data)), "\n")
				if len(steps) != 1 || steps[0] != "status --json --verify-relay" {
					t.Fatalf("unverifiable identity must stop before touching the service: %v", steps)
				}
				return
			}
			if err != nil {
				t.Fatalf("installer: %v\n%s", err, output)
			}
			data, err := os.ReadFile(trace)
			if err != nil {
				t.Fatal(err)
			}
			steps := strings.Split(strings.TrimSpace(string(data)), "\n")
			wantStatus := "status --json"
			if tc.wantVerify {
				wantStatus += " --verify-relay"
			}
			if len(steps) < 2 || steps[0] != wantStatus {
				t.Fatalf("installer did not check the expected identity: %v", steps)
			}
			if tc.wantRestart {
				if len(steps) != 3 || !strings.HasPrefix(steps[1], "service install --enroll-code-file ") || steps[2] != "status --json" {
					t.Fatalf("a fresh code must be activated by a restarting install: %v", steps)
				}
				if data, err := os.ReadFile(state); err != nil || string(data) != code {
					t.Fatalf("service did not receive the new code: %v", err)
				}
			} else if len(steps) != 2 || steps[1] != "service install" {
				t.Fatalf("upgrade must preserve the service: %v", steps)
			}
		})
	}
}
