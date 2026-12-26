//go:build windows

package relay

import (
	"bytes"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lumenlanai/kite/ext"
)

func TestPowerShellInstallReconcilesEnrollmentBeforeRestart(t *testing.T) {
	const code = "ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopq"
	// Run the rendered registration block in Windows PowerShell 5. The fixture
	// stands in for the downloaded binary and records how it was invoked.
	for _, tc := range []struct {
		name, code, verified string
		verify, restart      bool
		unverified           bool
	}{
		{name: "upgrade", verified: "false"},
		{name: "verified", code: code, verified: "true", verify: true},
		{name: "recover", code: code, verified: "false", verify: true, restart: true},
		{name: "unverified", code: code, verified: "unverified", verify: true, unverified: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var rendered bytes.Buffer
			a := newTestApp()
			seedInstallRelease(t, a, "", false, false, 1)
			if err := a.Containers().WriteInstallScript(&rendered, ext.InstallParams{
				RelayWS: "wss://here.example/v1/daemon/connect", DaemonReleaseBase: "https://release.example", EnrollCode: tc.code,
			}, true); err != nil {
				t.Fatal(err)
			}
			_, block, ok := strings.Cut(rendered.String(), "$status = & $DaemonBin status")
			block, _, end := strings.Cut(block, "$script:KitePhase = '连接服务器'")
			if !ok || !end {
				t.Fatal("registration block missing")
			}
			dir := t.TempDir()
			path := filepath.Join(dir, "install-fixture.ps1")
			fixture := `
$ErrorActionPreference = 'Stop'
$ConfDir = $env:KITE_TEST_INSTALL_DIR
$InstallArgs = @()
$Reset = $false
function Info($message) {}
function Die($message) { throw $message }
$DaemonBin = {
  Add-Content -LiteralPath (Join-Path $ConfDir 'trace') -Value ($args -join ' ')
  if ($args[0] -eq 'status') {
    if (($args -contains '--verify-relay') -and $env:KITE_TEST_VERIFIED -eq 'unverified') {
      [Console]::Error.WriteLine('暂时连不上云鸢，先保留这台电脑原来的接入；若网页上它一直离线，网络恢复后再运行一次安装命令。')
      $global:LASTEXITCODE = 3
      return
    }
    $value = if ($args -contains '--verify-relay') { $env:KITE_TEST_VERIFIED } else { 'true' }
    '{"enrolled":' + $value + '}'
  } elseif ($args -contains '--enroll-code-file') {
    if (Test-Path -LiteralPath (Join-Path $ConfDir 'enroll-code')) { throw 'Code exposed before stop' }
    if ([IO.File]::ReadAllText($args[3]) -ne $env:KITE_TEST_CODE) { throw 'Installer lost the new code' }
    Move-Item -LiteralPath $args[3] -Destination (Join-Path $ConfDir 'activated')
  }
  $global:LASTEXITCODE = 0
}
`
			t.Setenv("KITE_TEST_INSTALL_DIR", dir)
			t.Setenv("KITE_TEST_VERIFIED", tc.verified)
			t.Setenv("KITE_TEST_CODE", code)
			t.Setenv("KITE_ENROLL_TICKET", "")
			if err := os.WriteFile(path, []byte("\xef\xbb\xbf"+fixture+"$status = & $DaemonBin status"+block), 0o600); err != nil {
				t.Fatal(err)
			}
			cmd := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", path)
			wantStatus := "status --json"
			if tc.verify {
				wantStatus += " --verify-relay"
			}
			output, err := cmd.CombinedOutput()
			if tc.unverified {
				if err == nil || !strings.Contains(string(output), "先保留这台电脑原来的接入") {
					t.Fatalf("installer must stop with the keep notice: %v\n%s", err, output)
				}
				trace, readErr := os.ReadFile(filepath.Join(dir, "trace"))
				if readErr != nil {
					t.Fatal(readErr)
				}
				steps := strings.Split(strings.TrimSpace(string(trace)), "\r\n")
				if len(steps) != 1 || steps[0] != wantStatus {
					t.Fatalf("unverifiable identity must stop before touching the service: %q", steps)
				}
				for _, name := range []string{"enroll-code", "activated"} {
					if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
						t.Fatalf("installer wrote or activated a code before verification: %s (%v)", name, err)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("installer registration: %v\n%s", err, output)
			}
			trace, err := os.ReadFile(filepath.Join(dir, "trace"))
			if err != nil {
				t.Fatal(err)
			}
			steps := strings.Split(strings.TrimSpace(string(trace)), "\r\n")
			if len(steps) != 2 || steps[0] != wantStatus {
				t.Fatalf("unexpected registration steps: %q", steps)
			}
			if tc.restart {
				if !strings.HasPrefix(steps[1], "service install --enroll-code-file ") {
					t.Fatalf("a fresh code must be activated by a restarting install: %q", steps)
				}
			} else if steps[1] != "service install" {
				t.Fatalf("upgrade must preserve the service: %q", steps)
			}
		})
	}

	// The launcher matches and the daemon does not: nothing is excluded, elevated or installed.
	a := newTestApp()
	seedInstallRelease(t, a, "published", false, false, 1)
	var rendered bytes.Buffer
	if err := a.Containers().WriteInstallScript(&rendered, ext.InstallParams{
		RelayWS: "wss://here.example/v1/daemon/connect", DaemonReleaseBase: "https://release.example",
	}, true); err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	temp, script, runner := filepath.Join(dir, "tmp"), filepath.Join(dir, "install.ps1"), filepath.Join(dir, "run.ps1")
	stubs := `
[Console]::OutputEncoding = [Text.Encoding]::UTF8
function Invoke-WebRequest { param($Uri, $OutFile, [switch]$UseBasicParsing)
  [IO.File]::WriteAllText($OutFile, $(if ($Uri -like '*kite-launcher-*') { 'published' } else { 'swapped' })) }
function Get-MpPreference { Set-Content -LiteralPath $env:KITE_TEST_ELEVATED -Value 'exclusion' }
function Add-MpPreference { Set-Content -LiteralPath $env:KITE_TEST_ELEVATED -Value 'exclusion' }
function Start-Process { Set-Content -LiteralPath $env:KITE_TEST_ELEVATED -Value 'elevation' }
& ([scriptblock]::Create([IO.File]::ReadAllText($env:KITE_TEST_SCRIPT)))
`
	for path, data := range map[string]string{script: rendered.String(), runner: stubs} {
		if err := os.WriteFile(path, []byte("\xef\xbb\xbf"+data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(temp, 0o700); err != nil {
		t.Fatal(err)
	}
	for name, value := range map[string]string{
		"TEMP": temp, "TMP": temp, "KITE_TEST_SCRIPT": script, "KITE_TEST_ELEVATED": filepath.Join(dir, "elevated"),
		"KITE_INSTALL_DIR": filepath.Join(dir, "install"), "KITE_DAEMON_PAYLOAD_DIR": filepath.Join(dir, "payload"), "KITE_CONF_DIR": filepath.Join(dir, "conf"),
	} {
		t.Setenv(name, value)
	}
	output, err := exec.CommandContext(t.Context(), "powershell.exe", "-NoProfile", "-NonInteractive", "-ExecutionPolicy", "Bypass", "-File", runner).CombinedOutput()
	if err == nil || !strings.Contains(string(output), "与发布的不一致") {
		t.Fatalf("installer must stop on a swapped daemon: %v\n%s", err, output)
	}
	for _, name := range []string{"elevated", "install", "payload", "conf"} {
		if _, err := os.Stat(filepath.Join(dir, name)); !os.IsNotExist(err) {
			t.Errorf("stopped installer touched %s: %v", name, err)
		}
	}
	if left, err := os.ReadDir(temp); err != nil || len(left) != 0 {
		t.Errorf("temporary files left: %v %v", left, err)
	}
}
