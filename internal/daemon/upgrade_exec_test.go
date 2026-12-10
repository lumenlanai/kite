package daemon

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/internal/selfupdate"
	"github.com/lumenlanai/kite/internal/updatedownload"
	"github.com/lumenlanai/kite/lib/deployprofile"
	"github.com/lumenlanai/kite/lib/release"
	"github.com/lumenlanai/kite/wire"

	"github.com/klauspost/compress/zstd"
	"go.uber.org/zap"
)

// devSigningKey 加载与 testdata 公钥配对的开发私钥。
func devSigningKey(t *testing.T) ed25519.PrivateKey {
	t.Helper()
	pemBytes, err := os.ReadFile("../../lib/release/testdata/DEV_ONLY_signing_key.pem")
	if err != nil {
		t.Fatalf("读 dev 私钥固件失败：%v", err)
	}
	block, _ := pem.Decode(pemBytes)
	key, err := x509.ParsePKCS8PrivateKey(block.Bytes)
	if err != nil {
		t.Fatalf("解析 dev 私钥失败：%v", err)
	}
	return key.(ed25519.PrivateKey)
}

// devTestPubkey 加载与 devSigningKey 配对的 testdata 公钥供测试验签。
func devTestPubkey(t *testing.T) ed25519.PublicKey {
	t.Helper()
	pemBytes, err := os.ReadFile("../../lib/release/testdata/release_signing_pubkey.pem")
	if err != nil {
		t.Fatalf("读 dev 公钥固件失败：%v", err)
	}
	pub, err := release.ParsePublicKeyPEM(pemBytes)
	if err != nil {
		t.Fatalf("解析 dev 公钥失败：%v", err)
	}
	return pub
}

// fakeRelease 在 httptest 上架一个 /download/<version>/ 目录：manifest.json(.sig) + 资产二进制。
// 资产是一段 shell 脚本：`<path> version` 会打印 "kite-daemon <version>"，过 selfCheck。
type fakeRelease struct {
	srv      *httptest.Server
	signKey  ed25519.PrivateKey
	signWith ed25519.PrivateKey // 实际签名用的钥（默认 = signKey；错签测试时换成别的）
}

func newFakeRelease(t *testing.T, version, minVersion string, tamperBinary bool, manifestVersionOverride string, extraAssets ...string) *fakeRelease {
	t.Helper()
	signKey := devSigningKey(t)
	fr := &fakeRelease{signKey: signKey, signWith: signKey}

	asset := daemonAssetName()
	binContent := []byte("#!/bin/sh\necho kite-daemon " + version + "\n")
	// 算清单里登记的 sha256（基于「真」内容）；tamperBinary 时服务端发改过的内容 → sha 对不上。
	served := binContent
	if tamperBinary {
		served = append([]byte("#!/bin/sh\necho kite-daemon "+version+"\n"), '#') // 多一字节
	}
	sumHex, _ := release.SHA256Hex(strings.NewReader(string(binContent)))

	mv := version
	if manifestVersionOverride != "" {
		mv = manifestVersionOverride
	}
	m := &release.Manifest{
		Version:    mv,
		MinVersion: minVersion,
		Artifacts:  map[string]string{asset: sumHex},
	}
	for _, name := range extraAssets {
		if name != asset {
			m.Artifacts[name] = fmt.Sprintf("%x", sha256.Sum256([]byte(name)))
		}
	}
	raw, err := m.MarshalCanonical()
	if err != nil {
		t.Fatal(err)
	}

	mux := http.NewServeMux()
	prefix := "/download/" + version
	mux.HandleFunc(prefix+"/manifest.json", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(raw)
	})
	mux.HandleFunc(prefix+"/manifest.json.sig", func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(release.SignBytes(fr.signWith, raw))
	})
	mux.HandleFunc(prefix+"/"+asset, func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(served)
	})
	fr.srv = httptest.NewServer(mux)
	t.Cleanup(fr.srv.Close)
	return fr
}

// newExec 造一个指向临时安装目录的执行器，exit 注入为记录而非真退进程。
func newExec(t *testing.T, fr *fakeRelease, current string) (*upgradeExecutor, string, *bool, *[]string) {
	t.Helper()
	dir := t.TempDir()
	installPath := filepath.Join(dir, selfupdate.DaemonBinaryName())
	if err := os.WriteFile(installPath, []byte("#!/bin/sh\necho kite-daemon "+current+"\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	exited := false
	var mu sync.Mutex
	var events []string
	ex := &upgradeExecutor{
		http:            fr.srv.Client(),
		releaseBase:     fr.srv.URL,
		currentBaseline: release.Baseline(current), // 基线身份（正式版 target 按它判收敛）
		currentVer:      current,                   // 完整 buildRef
		pubkeys:         []ed25519.PublicKey{devTestPubkey(t)},
		installPath:     installPath,
		log:             zap.NewNop(),
		audit: func(level, event, detail string) {
			mu.Lock()
			events = append(events, event)
			mu.Unlock()
		},
		sleep: func(time.Duration) {},
		exit:  func() { exited = true },
	}
	return ex, installPath, &exited, &events
}

func hasEvent(events []string, want string) bool {
	for _, e := range events {
		if e == want {
			return true
		}
	}
	return false
}

func TestUpgradeHappyPath(t *testing.T) {
	fr := newFakeRelease(t, "v0.1.0-rc2", "v0.1.0-rc1", false, "",
		"kite-daemon-linux-amd64", "kite-daemon-linux-arm64", "kite-daemon-darwin-amd64",
		"kite-daemon-darwin-arm64", "kite-daemon-windows-amd64.exe", "kite-daemon-windows-arm64.exe",
		"kite-server-linux-amd64.tar.gz")
	ex, installPath, exited, events := newExec(t, fr, "v0.1.0-rc1")
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc2"})

	if !*exited {
		t.Fatal("happy path 应触发 exit（重启拉新版）")
	}
	got, _ := os.ReadFile(installPath)
	if !strings.Contains(string(got), "v0.1.0-rc2") {
		t.Fatalf("安装路径未被替换为新版：%s", got)
	}
	if _, err := os.Stat(installPath + ".old"); err != nil {
		t.Fatalf(".old 备份应存在：%v", err)
	}
	if _, err := os.Stat(filepath.Join(filepath.Dir(installPath), selfupdate.MarkerName)); err != nil {
		t.Fatalf("update-pending 标记应存在：%v", err)
	}
	if !hasEvent(*events, "replaced") {
		t.Fatalf("应记 replaced 审计，得 %v", *events)
	}
}

func TestUpgradeRejectsTamperedBinary(t *testing.T) {
	fr := newFakeRelease(t, "v0.1.0-rc2", "v0.1.0-rc1", true /*tamper*/, "")
	ex, installPath, exited, events := newExec(t, fr, "v0.1.0-rc1")
	orig, _ := os.ReadFile(installPath)
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc2"})

	if *exited {
		t.Fatal("sha256 不符不应替换 / 退出")
	}
	got, _ := os.ReadFile(installPath)
	if string(got) != string(orig) {
		t.Fatal("拒装后安装二进制应保持原样")
	}
	if !hasEvent(*events, "artifact-mismatch") {
		t.Fatalf("应记 artifact-mismatch，得 %v", *events)
	}
}

func TestUpgradeRejectsBadSignature(t *testing.T) {
	fr := newFakeRelease(t, "v0.1.0-rc2", "v0.1.0-rc1", false, "")
	// 用一把**不同**的钥签 → 与编译进 daemon 的公钥不配 → 验签必败（模拟 relay 失陷换签名）。
	_, other, _ := ed25519.GenerateKey(nil)
	fr.signWith = other
	ex, installPath, exited, events := newExec(t, fr, "v0.1.0-rc1")
	secondWrongKey, _, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	ex.pubkeys = append(ex.pubkeys, secondWrongKey)
	orig, _ := os.ReadFile(installPath)
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc2"})

	if *exited {
		t.Fatal("验签失败不应替换 / 退出")
	}
	if got, _ := os.ReadFile(installPath); string(got) != string(orig) {
		t.Fatal("验签失败后安装二进制应保持原样")
	}
	if !hasEvent(*events, "signature-invalid") {
		t.Fatalf("应记 signature-invalid 告警，得 %v", *events)
	}
}

func TestUpgradeRejectsDowngrade(t *testing.T) {
	// 目标 rc1 比当前 rc3 旧 → 预检即拒，不下载。
	fr := newFakeRelease(t, "v0.1.0-rc1", "v0.1.0-rc1", false, "")
	ex, _, exited, events := newExec(t, fr, "v0.1.0-rc3")
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc1"})
	if *exited {
		t.Fatal("降级不应替换 / 退出")
	}
	if !hasEvent(*events, "downgrade-request") {
		t.Fatalf("应记 downgrade-request 告警，得 %v", *events)
	}
}

func TestUpgradeRejectsBelowMinVersion(t *testing.T) {
	// 目标 rc3 比当前 rc1 新（过预检），但清单 minVersion=rc5 → 完整校时被 min 下限挡。
	fr := newFakeRelease(t, "v0.1.0-rc3", "v0.1.0-rc5", false, "")
	ex, _, exited, events := newExec(t, fr, "v0.1.0-rc1")
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc3"})
	if *exited {
		t.Fatal("低于 minVersion 不应替换 / 退出")
	}
	if !hasEvent(*events, "downgrade-request") {
		t.Fatalf("应记 downgrade-request（含 min 下限），得 %v", *events)
	}
}

func TestUpgradeRejectsVersionMismatch(t *testing.T) {
	// 清单 version 与下发目标不符（签名有效但版本对不上）→ 拒。
	fr := newFakeRelease(t, "v0.1.0-rc2", "v0.1.0-rc1", false, "v0.1.0-rc9" /*清单谎报 rc9*/)
	ex, _, exited, events := newExec(t, fr, "v0.1.0-rc1")
	ex.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc2"})
	if *exited {
		t.Fatal("版本不符不应替换 / 退出")
	}
	if !hasEvent(*events, "version-mismatch") {
		t.Fatalf("应记 version-mismatch 告警，得 %v", *events)
	}
}

func TestUpgradeResumedBinaryStillVerified(t *testing.T) {
	for _, tamper := range []bool{false, true} {
		t.Run(fmt.Sprint(tamper), func(t *testing.T) {
			fr := newFakeRelease(t, "v0.2.3", "v0.2.2", false, "")
			ex, install, exited, events := newExec(t, fr, "v0.2.2")
			original, _ := os.ReadFile(install)
			now := time.Date(2026, 10, 28, 0, 0, 0, 0, time.UTC)
			ex.now = func() time.Time { return now }
			body := []byte("#!/bin/sh\necho kite-daemon v0.2.3\n")
			originalHandler := fr.srv.Config.Handler
			binaryCalls := 0
			fr.srv.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if !strings.HasSuffix(r.URL.Path, "/"+daemonAssetName()) {
					originalHandler.ServeHTTP(w, r)
					return
				}
				binaryCalls++
				if binaryCalls == 1 {
					w.Header().Set("Content-Length", fmt.Sprint(len(body)))
					_, _ = w.Write(body[:10])
					return
				}
				if got := r.Header.Get("Range"); got != "bytes=10-" {
					t.Errorf("resume header=%q", got)
				}
				remainder := append([]byte(nil), body[10:]...)
				if tamper {
					remainder[0] = '!'
				}
				w.Header().Set("Content-Range", fmt.Sprintf("bytes 10-%d/%d", len(body)-1, len(body)))
				w.WriteHeader(206)
				_, _ = w.Write(remainder)
			})
			cmd := wire.DaemonUpgrade{TargetVersion: "v0.2.3"}
			if got := ex.run(cmd); got != outcomeDownloadRetry {
				t.Fatalf("interrupted outcome=%v", got)
			}
			if *exited {
				t.Fatal("partial binary installed")
			}
			now = now.Add(5 * time.Minute)
			fresh := *ex
			got := fresh.run(cmd)
			if tamper {
				if got != outcomeFailed || *exited || !hasEvent(*events, "artifact-mismatch") {
					t.Fatalf("tampered resume accepted: outcome=%v events=%v", got, *events)
				}
				if data, _ := os.ReadFile(install); string(data) != string(original) {
					t.Fatal("current binary changed after digest mismatch")
				}
			} else if got != outcomeApplied || !*exited {
				t.Fatalf("valid resume failed: outcome=%v events=%v", got, *events)
			}
		})
	}
}

func TestAutoUpdateRequiresTrustedChannel(t *testing.T) {
	publicKey := devTestPubkey(t)
	publicBase64 := base64.StdEncoding.EncodeToString(publicKey)
	const base, mirror = "https://releases.example.test", "https://mirror.example.test/kite"
	t.Cleanup(func() { _ = ApplyOptions(Options{}) })
	for _, tc := range []struct {
		name, mirror, wantBase string
		release                deployprofile.Daemon
		wantError              bool
	}{
		{name: "no channel", mirror: mirror},
		{name: "base", release: deployprofile.Daemon{ReleaseBase: base, ReleasePublicKey: publicBase64}, wantBase: base},
		{name: "mirror only", release: deployprofile.Daemon{ReleasePublicKey: publicBase64}, mirror: mirror + "/", wantBase: mirror},
		{name: "invalid mirror", release: deployprofile.Daemon{ReleaseBase: base, ReleasePublicKey: publicBase64}, mirror: mirror + "?download=1", wantBase: base},
		{name: "missing key", release: deployprofile.Daemon{ReleaseBase: base}, wantError: true},
		{name: "bad key", release: deployprofile.Daemon{ReleaseBase: base, ReleasePublicKey: "invalid base64"}, wantError: true},
		{name: "insecure base", release: deployprofile.Daemon{ReleaseBase: "http://releases.example.test", ReleasePublicKey: publicBase64}, wantError: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("KITE_DAEMON_RELEASE_MIRROR", tc.mirror)
			err := ApplyOptions(Options{Profile: deployprofile.Profile{Schema: 1, Name: "team", Region: "private", Daemon: tc.release}})
			if (err != nil) != tc.wantError {
				t.Fatalf("ApplyOptions error = %v, want error %t", err, tc.wantError)
			}
			if tc.wantError {
				return
			}
			ctx, cancel := context.WithCancel(t.Context())
			t.Cleanup(cancel)
			link := NewRelayLink(ctx, &Config{}, zap.NewNop())
			if got := slices.Contains(link.caps(), wire.CapAutoUpdate); got != (tc.wantBase != "") {
				t.Fatalf("CapAutoUpdate = %t for wantBase %q", got, tc.wantBase)
			}
			executor := link.newUpgradeExecutor("")
			if executor.releaseBase != tc.wantBase {
				t.Fatalf("release base = %q, want %q", executor.releaseBase, tc.wantBase)
			}
			if (tc.release.ReleasePublicKey == "" && len(executor.pubkeys) != 0) ||
				(tc.release.ReleasePublicKey != "" && !reflect.DeepEqual(executor.pubkeys, []ed25519.PublicKey{publicKey})) {
				t.Fatal("executor did not use exactly the configured release keys")
			}
		})
	}
}

// TestUpgradeDownloadModes exercises patch -> compressed -> full fallback with the trusted channel key.
func TestUpgradeDownloadModes(t *testing.T) {
	const releaseBase = "https://releases.example.test"
	pub, priv := devTestPubkey(t), devSigningKey(t)
	profile := deployprofile.Profile{Schema: 1, Name: "team", Region: "private", Daemon: deployprofile.Daemon{
		ReleaseBase: releaseBase, ReleasePublicKey: base64.StdEncoding.EncodeToString(pub),
	}}
	if err := ApplyOptions(Options{Profile: profile}); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = ApplyOptions(Options{}) })
	for _, tc := range []struct {
		name                                       string
		pack, patch, mirror                        bool
		patchKind, wantMode, wantEvent, wantDetail string
	}{
		{name: "full", wantMode: "full"},
		{name: "team-release-mirror", mirror: true, wantMode: "full"},
		{name: "compressed", pack: true, wantMode: "compressed"},
		{name: "delta", pack: true, patch: true, wantMode: "delta"},
		{name: "patch-missing-server", pack: true, patch: true, patchKind: "404", wantMode: "compressed", wantEvent: "delta-fallback", wantDetail: "patch_fetch_failed"},
		{name: "patch-bad-stream", pack: true, patch: true, patchKind: "invalid", wantMode: "compressed", wantEvent: "delta-fallback", wantDetail: "patch_apply_failed"},
		{name: "patch-wrong-result", pack: true, patch: true, patchKind: "mismatch", wantMode: "compressed", wantEvent: "delta-fallback", wantDetail: "patch_mismatch"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			old := []byte("#!/bin/sh\necho old\n#" + strings.Repeat("abcdefghijklmnop", 512) + "\n")
			target := []byte("#!/bin/sh\necho kite-daemon v0.1.0-rc2\n#" + strings.Repeat("abcdefghijklmnop", 512) + "\n")
			encode := func(data []byte, dict []byte) []byte {
				t.Helper()
				opts := []zstd.EOption{}
				if dict != nil {
					opts = append(opts, zstd.WithEncoderDictRaw(0, dict))
				}
				z, err := zstd.NewWriter(nil, opts...)
				if err != nil {
					t.Fatal(err)
				}
				defer z.Close()
				return z.EncodeAll(data, nil)
			}
			pack := encode(target, nil)
			patchTarget := target
			if tc.patchKind == "mismatch" {
				patchTarget = []byte("wrong decoded target")
			}
			patch := encode(patchTarget, old)
			if tc.patchKind == "invalid" {
				patch = []byte("invalid zstd")
			}
			digest := func(b []byte) string { return fmt.Sprintf("%x", sha256.Sum256(b)) }
			asset := daemonAssetName()
			manifest := &release.Manifest{Version: "v0.1.0-rc2", MinVersion: "v0.1.0-rc1", Artifacts: map[string]string{asset: digest(target)}}
			if tc.pack {
				manifest.Packed = map[string]release.PackedArtifact{asset: {File: "kite-pack-test.zst", SHA256: digest(pack), Size: int64(len(pack))}}
			}
			if tc.patch {
				manifest.Patches = map[string][]release.PatchArtifact{asset: {{FromVersion: "v0.1.0-rc1", FromSHA256: digest(old), File: "kite-patch-test.zst", SHA256: digest(patch), Size: int64(len(patch))}}}
			}
			raw, err := manifest.MarshalCanonical()
			if err != nil {
				t.Fatal(err)
			}
			counts := map[string]int{}
			handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				name := filepath.Base(r.URL.Path)
				counts[name]++
				switch name {
				case "manifest.json":
					_, _ = w.Write(raw)
				case "manifest.json.sig":
					_, _ = w.Write(release.SignBytes(priv, raw))
				case "kite-pack-test.zst":
					_, _ = w.Write(pack)
				case "kite-patch-test.zst":
					if tc.patchKind == "404" {
						http.NotFound(w, r)
					} else {
						_, _ = w.Write(patch)
					}
				case asset:
					_, _ = w.Write(target)
				default:
					http.NotFound(w, r)
				}
			})
			var srv *httptest.Server
			if tc.mirror {
				srv = httptest.NewTLSServer(handler)
			} else {
				srv = httptest.NewServer(handler)
			}
			defer srv.Close()
			dir := t.TempDir()
			install := filepath.Join(dir, "candidate")
			if err := os.WriteFile(install, old, 0700); err != nil {
				t.Fatal(err)
			}
			var events []string
			var replacedMode string
			var replacedBytes int64
			e := &upgradeExecutor{http: srv.Client(), releaseBase: srv.URL, currentBaseline: "v0.1.0", currentVer: "v0.1.0-rc1", pubkeys: []ed25519.PublicKey{pub}, installPath: install, log: zap.NewNop(), sleep: func(time.Duration) {}, exit: func() {}, audit: func(_, event, detail string) { events = append(events, event+":"+detail) }, auditDownload: func(_, _, _, mode string, n int64) { replacedMode = mode; replacedBytes = n }}
			t.Setenv("KITE_DAEMON_RELEASE_MIRROR", "")
			if tc.mirror {
				t.Setenv("KITE_DAEMON_EDITION", "team")
				t.Setenv("KITE_DAEMON_RELEASE_MIRROR", srv.URL+"/")
			}
			link := &RelayLink{log: zap.NewNop()}
			executor := link.newUpgradeExecutor(install)
			if !reflect.DeepEqual(executor.pubkeys, []ed25519.PublicKey{pub}) {
				t.Fatal("upgrade executor did not use the channel public keys")
			}
			e.pubkeys = executor.pubkeys
			if tc.mirror {
				e.releaseBase = executor.releaseBase
				e.http.CheckRedirect = executor.http.CheckRedirect
				if e.releaseBase != srv.URL {
					t.Fatalf("team release base=%q, want %q", e.releaseBase, srv.URL)
				}
			} else if executor.releaseBase != releaseBase {
				t.Fatalf("release base=%q, want channel release base %q", executor.releaseBase, releaseBase)
			}
			if got := e.run(wire.DaemonUpgrade{TargetVersion: "v0.1.0-rc2"}); got != outcomeApplied {
				t.Fatalf("outcome %v; events %v", got, events)
			}
			got, err := os.ReadFile(install)
			if err != nil || !bytes.Equal(got, target) {
				t.Fatalf("candidate bytes mismatch: %v", err)
			}
			d, err := selfupdate.ReadLastDownload(dir)
			if err != nil || d.Mode != tc.wantMode || replacedMode != tc.wantMode || d.Bytes != replacedBytes {
				t.Fatalf("download %+v audit=%s/%d err=%v", d, replacedMode, replacedBytes, err)
			}
			var wantBytes int64
			if counts[asset] != 0 {
				wantBytes += int64(len(target))
			}
			if counts["kite-pack-test.zst"] != 0 {
				wantBytes += int64(len(pack))
			}
			if counts["kite-patch-test.zst"] != 0 && tc.patchKind != "404" {
				wantBytes += int64(len(patch))
			}
			if d.Bytes != wantBytes {
				t.Fatalf("network bytes = %d, want %d", d.Bytes, wantBytes)
			}
			state, err := os.ReadFile(filepath.Join(dir, updatedownload.StateName))
			if err != nil {
				t.Fatal(err)
			}
			var reserved struct {
				Files map[string]struct {
					Attempts []time.Time `json:"attempts"`
				} `json:"files"`
			}
			if err := json.Unmarshal(state, &reserved); err != nil {
				t.Fatal(err)
			}
			if len(reserved.Files) != 1 {
				t.Fatalf("download reservations: %s", state)
			}
			for _, record := range reserved.Files {
				if len(record.Attempts) != 1 {
					t.Fatalf("download reservations: %s", state)
				}
			}
			if tc.wantEvent != "" && !hasEvent(events, tc.wantEvent+":"+tc.wantDetail) {
				t.Fatalf("missing fallback %s:%s in %v", tc.wantEvent, tc.wantDetail, events)
			}
			if tc.wantMode != "full" && counts[asset] != 0 {
				t.Fatalf("unexpected full GET: %v", counts)
			}
			if tc.wantMode == "delta" && counts["kite-pack-test.zst"] != 0 {
				t.Fatalf("unexpected pack GET: %v", counts)
			}
		})
	}
}
