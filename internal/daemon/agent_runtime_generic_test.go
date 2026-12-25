package daemon

import (
	"archive/zip"
	"bytes"
	"context"
	"crypto/sha512"
	"crypto/x509"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

// fakeDownloader 让安装路径在不联网的情况下跑完整条流水线；只有失败原因与重试由用例控制。
type fakeDownloader struct {
	file  string
	fail  error
	calls int
}

func (f *fakeDownloader) Download(context.Context, runtimedl.Artifact) (string, error) {
	f.calls++
	if f.fail != nil {
		err := f.fail
		f.fail = nil // 第二次（retry=true）成功
		return "", err
	}
	return f.file, nil
}
func (f *fakeDownloader) Reset(string) error                  { return nil }
func (f *fakeDownloader) NextRetry(string) (time.Time, error) { return time.Time{}, nil }

// fakeCLIScript 是生产形态归档里的入口：--version 打印版本；其余参数一直跑到 stdin 关闭（模拟在跑的会话）。
func fakeCLIScript(version string) []byte {
	return []byte("#!/bin/sh\nif [ \"$1\" = \"--version\" ]; then echo \"fakecli " + version + "\"; exit 0; fi\nif [ \"$1\" = \"exec\" ]; then exit 0; fi\nread line\n")
}

// fakeCLIArchive 造一个生产形态的归档：一个可执行入口 + 一个数据文件。
func fakeCLIArchive(t *testing.T, dir, version string) (string, string, int64) {
	t.Helper()
	data := runtimeTestTar(t, []runtimeTarFile{{"bin/fakecli", fakeCLIScript(version), 0, 0o755}, {"share/data.txt", []byte("locked payload"), 0, 0o644}})
	path := filepath.Join(dir, "fakecli-"+version+".tar.gz")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	return path, runtimeTestDigest(data), int64(len(data))
}

// newFakeVendorRuntime 用一个隔离的根造一家受管运行时，并登记成 agentRuntimeFor 返回的那一个，
// 好让真实入口（安装帧、启动解析、探测）拿到它。KITE_DAEMON_AGENTS_DIR 指到同一个根。
func newFakeVendorRuntime(t *testing.T, lock agents.Lock) *agentVendorRuntime {
	t.Helper()
	applyFixtureDeployment(t)
	base := t.TempDir()
	t.Setenv(dshAgentsDirEnv, filepath.Join(base, "agents", "dsh"))
	vendor := lock.Vendor
	root := filepath.Join(base, "agents", vendor)
	r := newAgentVendorRuntime(vendor, lock, root)
	r.free = func(string) (uint64, error) { return ^uint64(0), nil }
	key := vendor + "\x00" + root
	agentVendorMu.Lock()
	agentVendorRuntimes[key] = r
	agentVendorMu.Unlock()
	t.Cleanup(func() {
		r.single.Lock()   // 等后台安装放手再清目录
		r.single.Unlock() //nolint:staticcheck // SA2001：只为等后台安装放手
		agentVendorMu.Lock()
		delete(agentVendorRuntimes, key)
		agentVendorMu.Unlock()
	})
	return r
}

func installLock(t *testing.T, file string, digest string, size int64, version string) agents.Lock {
	t.Helper()
	platform := runtimePlatform(runtime.GOOS, runtime.GOARCH)
	return agents.Lock{
		Vendor: "codex", Kind: agents.KindArchive, Version: version, MinVersion: version,
		Source:    "mirror:codex/" + version + "/",
		Archive:   map[string]agents.Artifact{platform: {File: file, SHA256: digest, Size: size}},
		Entry:     map[string]string{platform: "bin/fakecli"},
		SelfCheck: []string{"--version"},
	}
}

// assertInstallReason 同时核对上报状态里的原因码与错误本身的原因码：
// 界面读的是状态里的那个，只对错误串做断言会让映射坏掉也看不出来。
func assertInstallReason(t *testing.T, r *agentVendorRuntime, err error, want string) {
	t.Helper()
	if got := r.snapshotInfo().Reason; got != want {
		t.Fatalf("上报原因 = %q，期望 %q（err=%v）", got, want, err)
	}
	if got := vendorInstallReasonOrEmpty(err); got != want {
		t.Fatalf("错误原因 = %q，期望 %q", got, want)
	}
}

// installLink 是收安装帧的真实 RelayLink：上行帧进 send，重探不碰本机真实 CLI。
func installLink() *RelayLink {
	return &RelayLink{log: zap.NewNop(), ctx: context.Background(), send: make(chan linkItem, 256),
		agentProbe: func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo { return nil }}
}

// sendInstallFrame 把一帧安装请求按 relay 下发的原样走解码 + 处理入口，返回这一帧之后上行的安装结果。
func sendInstallFrame(t *testing.T, l *RelayLink, req wire.InstallAgent) []wire.AgentInstallResult {
	t.Helper()
	f, err := wire.NewFrame(wire.TypeInstallAgent, req)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeInstallAgent(f)
	if err != nil {
		t.Fatal(err)
	}
	l.handleInstallAgent(decoded)
	var out []wire.AgentInstallResult
	for {
		select {
		case frame := <-l.send:
			var res wire.AgentInstallResult
			if frame.Type == wire.TypeAgentInstallResult && frame.Decode(&res) == nil {
				out = append(out, res)
			}
		default:
			return out
		}
	}
}

// npmFixture preserves real platform/package metadata and substitutes verified tarballs.
func npmFixture(t *testing.T, vendor string, raw ...[]byte) (r *agentVendorRuntime, setNode func(works bool)) {
	t.Helper()
	lock, ok := agents.Lookup(vendor)
	if !ok {
		t.Fatalf("安装表里没有 %s", vendor)
	}
	var tree map[string]any
	source := lock.Lockfile
	if len(raw) > 0 {
		source = raw[0]
	}
	if err := json.Unmarshal(source, &tree); err != nil {
		t.Fatal(err)
	}
	lock.Version = tree["packages"].(map[string]any)["node_modules/"+lock.Package].(map[string]any)["version"].(string)
	lock.MinVersion = lock.Version
	lock.Lockfile = source
	lock.PackageJSON, _ = json.Marshal(map[string]any{"private": true, "dependencies": map[string]string{lock.Package: lock.Version}})
	r = newFakeVendorRuntime(t, lock)
	dir := t.TempDir()
	entry, _ := lock.EntryPath(r.platform())
	d := &runtimeTestDownload{files: map[string]string{}, counts: map[string]int{}}
	r.newDownload = func(runtimedl.Options) (runtimedl.Client, error) { return d, nil }
	setNode = func(works bool) {
		node := "#!/bin/sh\nif [ \"$1\" = \"-e\" ]; then printf v24.0.0; exit 0; fi\nscript=\"$1\"; shift; exec /bin/sh \"$script\" \"$@\"\n"
		if !works {
			node = "#!/bin/sh\nexit 1\n"
		}
		top := "node-v24.0.0-" + r.platform() + "/"
		archive := runtimeTestTar(t, []runtimeTarFile{{top + "bin/node", []byte(node), 0, 0o755}, {top + "LICENSE", []byte("MIT"), 0, 0o644},

			{top + "include/node/node.h", []byte("dropped"), 0, 0o644}})
		sum := runtimeTestDigest(archive)
		path := filepath.Join(dir, sum+".tar.gz")
		if err := os.WriteFile(path, archive, 0o600); err != nil {
			t.Fatal(err)
		}
		d.files[sum] = path
		r.nodeFrom = func() (agents.Lock, error) {
			return agents.Lock{Source: "mirror:", Node: agents.NodeLock{Version: "24.0.0",
				Platforms: map[string]agents.Artifact{r.platform(): {File: "node-v24.0.0-" + r.platform() + ".tar.gz", SHA256: sum, Size: int64(len(archive))}}}}, nil
		}
	}
	setNode(true)
	for name, value := range tree["packages"].(map[string]any) {
		if name == "" {
			continue
		}
		pkg := value.(map[string]any)
		packageName := name[strings.LastIndex(name, "node_modules/")+len("node_modules/"):]
		payload := []byte("locked " + packageName + "@" + fmt.Sprint(pkg["version"]))
		files := []runtimeTarFile{{"package/data.txt", payload, 0, 0644}}
		if rel, ok := strings.CutPrefix(entry, name+"/"); ok && !strings.Contains(rel, "node_modules/") {
			files = append(files, runtimeTarFile{"package/" + rel, []byte("#!/bin/sh\necho " + lock.Version + "\n"), 0, 0644})
		}
		archive := runtimeTestTar(t, files)
		digest := sha512.Sum512(archive)
		integrity := "sha512-" + base64.StdEncoding.EncodeToString(digest[:])
		id, _ := runtimeNPMObjectID(integrity)
		path := filepath.Join(dir, id+".tgz")
		if err := os.WriteFile(path, archive, 0600); err != nil {
			t.Fatal(err)
		}
		d.files[id] = path
		pkg["integrity"] = integrity
		if name == "node_modules/"+r.lock.Package {
			r.lock.Integrity = integrity
		}
	}
	r.lock.Lockfile, _ = json.Marshal(tree)
	return r, setNode
}

// assertNoHalfInstall：失败之后暂存目录清空、没有正式版本目录、也没有受管标记。
func assertNoHalfInstall(t *testing.T, r *agentVendorRuntime) {
	t.Helper()
	if entries, _ := os.ReadDir(filepath.Join(r.root, ".st")); len(entries) != 0 {
		t.Fatalf("失败后暂存目录还留着 %d 项", len(entries))
	}
	if len(r.versionDirs()) != 0 || r.hasMarker() {
		t.Fatal("失败后不应该留下正式目录或受管标记")
	}
}

// C2：四类失败各回一个稳定的原因码，且重试之后能装好；安装帧走真实入口，资格只看安装表。
func TestAgentInstallFailureReasons(t *testing.T) {
	if testing.Short() {
		t.Skip("安装流水线要解包与起子进程")
	}
	dir := t.TempDir()
	archive, digest, size := fakeCLIArchive(t, dir, "1.2.3")

	t.Run("download_failed", func(t *testing.T) {
		lock := installLock(t, "fakecli-1.2.3.tar.gz", digest, size, "1.2.3")
		r := newFakeVendorRuntime(t, lock)
		r.download = &fakeDownloader{file: archive, fail: &runtimedl.Error{Reason: wire.AgentInstallReasonDownload}}
		err := r.install(context.Background(), "req-1", "user", false)
		assertInstallReason(t, r, err, wire.AgentInstallReasonDownload)
		if state := r.snapshotInfo().State; state != wire.AgentInstallStateFailed {
			t.Fatalf("state = %q", state)
		}
		assertNoHalfInstall(t, r)
		if err := r.install(context.Background(), "req-2", "user", true); err != nil {
			t.Fatalf("重试应当成功: %v", err)
		}
		if state := r.snapshotInfo().State; state != wire.AgentInstallStateReady {
			t.Fatalf("重试后 state = %q", state)
		}
		if !hasManagedMarker("codex") {
			t.Fatal("装好之后应当写下受管标记")
		}
	})

	t.Run("disk_space", func(t *testing.T) {
		lock := installLock(t, "fakecli-1.2.3.tar.gz", digest, size, "1.2.3")
		r := newFakeVendorRuntime(t, lock)
		r.free = func(string) (uint64, error) { return 1, nil }
		r.download = &fakeDownloader{file: archive}
		err := r.install(context.Background(), "req-3", "user", false)
		assertInstallReason(t, r, err, wire.AgentInstallReasonDiskSpace)
		if r.snapshotInfo().NeedBytes <= 0 {
			t.Fatal("disk_space 要带上需要多少字节")
		}
	})

	t.Run("permission_denied", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("Windows 的目录权限语义不同，这一条在 linux/macOS 上验")
		}
		lock := installLock(t, "fakecli-1.2.3.tar.gz", digest, size, "1.2.3")
		r := newFakeVendorRuntime(t, lock)
		if err := os.MkdirAll(r.root, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.Chmod(r.root, 0o500); err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = os.Chmod(r.root, 0o700) })
		r.download = &fakeDownloader{file: archive}
		err := r.install(context.Background(), "req-4", "user", false)
		assertInstallReason(t, r, err, wire.AgentInstallReasonPermission)
	})

	t.Run("npm_runtime_unavailable", func(t *testing.T) {
		r, setNode := npmFixture(t, "copilot")
		setNode(false)
		err := r.install(context.Background(), "npm-1", "user", false)
		assertInstallReason(t, r, err, wire.AgentInstallReasonRuntime)
		assertNoHalfInstall(t, r)
		setNode(true)
		if err := r.install(context.Background(), "npm-2", "user", true); err != nil {
			t.Fatal(err)
		}
	})

	t.Run("frames", func(t *testing.T) {
		lock := installLock(t, "fakecli-1.2.3.tar.gz", digest, size, "1.2.3")
		r := newFakeVendorRuntime(t, lock)
		dl := &fakeDownloader{file: archive}
		r.download = dl
		l := installLink()
		// 帧里的版本与本机锁定不同：不下载，只回一次 lock_mismatch；同号重发不再回。
		for i := 0; i < 2; i++ {
			got := sendInstallFrame(t, l, wire.InstallAgent{Agent: "codex", RequestID: "mismatch", Version: "9.9.9"})
			if want := 1 - i; len(got) != want || dl.calls != 0 || want == 1 && got[0].Reason != wire.AgentInstallReasonLockMismatch {
				t.Fatalf("第 %d 次 lock_mismatch 帧：结果 %+v，下载 %d 次", i+1, got, dl.calls)
			}
		}
		// 没有受管标记（从没装过）收到安装帧：照样进入安装，并回一次成功结果。
		if hasManagedMarker("codex") {
			t.Fatal("前提：此时还没有受管标记")
		}
		got := sendInstallFrame(t, l, wire.InstallAgent{Agent: "codex", RequestID: "first", Version: "1.2.3"})
		if len(got) != 1 || !got[0].OK || dl.calls != 1 || !hasManagedMarker("codex") {
			t.Fatalf("无标记的安装帧应当进入安装并回结果：%+v，下载 %d 次", got, dl.calls)
		}

		// DSH 走同一条版本比对：不下载、只回一次。
		dsh, d := runtimeFixture(t)
		dshManagerMu.Lock()
		old := dshManagerInst
		dshManagerInst = dsh.manager
		dshManagerMu.Unlock()
		t.Cleanup(func() { dshManagerMu.Lock(); dshManagerInst = old; dshManagerMu.Unlock() })
		for i := 0; i < 2; i++ {
			got := sendInstallFrame(t, l, wire.InstallAgent{Agent: agents.SelfVendor, RequestID: "dsh-mismatch", Version: "0.0.1"})
			if want := 1 - i; len(got) != want || len(d.counts) != 0 || want == 1 && got[0].Reason != wire.AgentInstallReasonLockMismatch {
				t.Fatalf("DSH 第 %d 次 lock_mismatch 帧：结果 %+v，下载 %v", i+1, got, d.counts)
			}
		}
	})
}

// C5：同一个归档装两次得到相同的入口摘要；校验不符拒装；按代修复、存活引用与「用到时更新」。
func TestAgentInstallReproducible(t *testing.T) {
	dir := t.TempDir()
	archive, digest, size := fakeCLIArchive(t, dir, "1.2.3")
	entrySHA := func(root string) string {
		got, _, err := runtimeHashFile(filepath.Join(root, "1.2.3", "bin", "fakecli"))
		if err != nil {
			t.Fatal(err)
		}
		return got
	}
	var sums []string
	for i := 0; i < 2; i++ {
		lock := installLock(t, "fakecli-1.2.3.tar.gz", digest, size, "1.2.3")
		r := newFakeVendorRuntime(t, lock)
		r.download = &fakeDownloader{file: archive}
		if err := r.install(context.Background(), "req-"+string(rune('a'+i)), "user", false); err != nil {
			t.Fatalf("第 %d 次安装: %v", i+1, err)
		}
		sums = append(sums, entrySHA(r.root))
	}
	if sums[0] != sums[1] {
		t.Fatalf("两次安装的入口摘要不同: %s vs %s", sums[0], sums[1])
	}

	// 同版本目录损坏：重装落到新的一代，不覆盖旧目录；标记写失败之后再装一次能补上。
	t.Run("repair_and_marker", func(t *testing.T) {
		r := newFakeVendorRuntime(t, installLock(t, "fakecli-1.2.3.tar.gz", digest, size, "1.2.3"))
		r.download = &fakeDownloader{file: archive}
		if err := os.MkdirAll(filepath.Join(r.markerPath(), "blocked"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := r.install(context.Background(), "m-1", "user", false); err == nil || r.hasMarker() {
			t.Fatal("受管标记写不进去时安装不能报成功")
		}
		if err := os.RemoveAll(r.markerPath()); err != nil {
			t.Fatal(err)
		}
		if err := r.install(context.Background(), "m-2", "user", false); err != nil || !r.hasMarker() {
			t.Fatalf("目录已提交、标记缺失：再装一次应当补上标记: %v", err)
		}
		if err := os.WriteFile(filepath.Join(r.root, "1.2.3", "bin", "fakecli"), []byte("#!/bin/sh\nexit 3\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		if _, ok := r.lockedDir(); ok {
			t.Fatal("前提：入口被改动后 lockedDir 不应命中")
		}
		if err := r.install(context.Background(), "m-3", "repair", false); err != nil {
			t.Fatalf("修复: %v", err)
		}
		if got, ok := r.lockedDir(); !ok || filepath.Base(got) != "1.2.3+g2" || len(r.versionDirs()) != 1 {
			t.Fatalf("修复应当落到新的一代并回收损坏的旧代：%s %v", got, r.versionDirs())
		}
	})

	// 下载缓存交回来的是 <sha256>.part：解包格式只看锁定文件名。走真实 downloader + httptest 源。
	t.Run("zip_from_part", func(t *testing.T) {
		var buf bytes.Buffer
		zw := zip.NewWriter(&buf)
		h := &zip.FileHeader{Name: "bin/fakecli", Method: zip.Deflate}
		h.SetMode(0o755)
		w, err := zw.CreateHeader(h)
		if err == nil {
			_, err = w.Write(fakeCLIScript("1.2.3"))
		}
		if err != nil || zw.Close() != nil {
			t.Fatal(err)
		}
		body := buf.Bytes()
		srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write(body) }))
		t.Cleanup(srv.Close)
		lock := installLock(t, "fakecli-1.2.3.zip", runtimeTestDigest(body), int64(len(body)), "1.2.3")
		lock.Source = srv.URL + "/runtimes/codex/1.2.3/"
		r := newFakeVendorRuntime(t, lock)
		pool := x509.NewCertPool()
		pool.AddCert(srv.Certificate())
		r.newDownload = func(o runtimedl.Options) (runtimedl.Client, error) { o.RootCAs = pool; return runtimedl.New(o) }
		if err := r.install(context.Background(), "zip", "user", false); err != nil {
			t.Fatalf("ZIP 发布物应当装上: %v", err)
		}
		info := wire.AgentInfo{}
		r.apply(&info)
		restored := newAgentVendorRuntime(r.vendor, r.lock, r.root).snapshotInfo().Download
		if info.InstallDownload == nil || info.InstallDownload.Bytes != int64(len(body)) || info.InstallDownload.Mode != wire.UpdateDownloadFull || restored == nil || *restored != *info.InstallDownload {
			t.Fatalf("download reading live=%+v restored=%+v", info.InstallDownload, restored)
		}
	})

	for _, vendor := range []string{"copilot", "qoder"} {
		t.Run("npm_"+vendor, func(t *testing.T) {
			t.Setenv("NPM_CONFIG_REGISTRY", "https://evil.invalid/")
			r, _ := npmFixture(t, vendor)
			if err := r.install(context.Background(), "npm-ok", "user", false); err != nil {
				t.Fatal(err)
			}
			c, err := managedRuntimeCommand(context.Background(), vendor, "--version")
			if err != nil {
				t.Fatal(err)
			}
			nodeDir := filepath.Join(filepath.Dir(r.root), "node", "24.0.0-"+r.platform())
			if c.launch.Exe != runtimeNodeExe(nodeDir, runtime.GOOS) || !managedPathWithin(c.launch.Prefix[0], r.root, runtime.GOOS) {
				t.Fatal("managed entry must use bundled Node")
			}
			if out, err := c.Output(); err != nil || strings.TrimSpace(string(out)) != r.lock.Version {
				t.Fatalf("version %q: %v", out, err)
			}
		})
	}

	// 存活引用：旧版仍在跑时连续升级两次也不删它；进程退出、引用释放后才回收。
	// 低于 minVersion 先装再起，不低于则照常起旧版、后台更新。
	t.Run("in_use_and_min_version", func(t *testing.T) {
		files := map[string]string{}
		locks := map[string]agents.Lock{}
		for _, v := range []string{"1.0.0", "2.0.0", "3.0.0", "4.0.0", "5.0.0"} {
			path, sum, n := fakeCLIArchive(t, dir, v)
			files[v], locks[v] = path, installLock(t, "fakecli-"+v+".tar.gz", sum, n, v)
		}
		r := newFakeVendorRuntime(t, locks["1.0.0"])
		use := func(v, min string) {
			r.lock, r.download = locks[v], &fakeDownloader{file: files[v]}
			r.lock.MinVersion = min
		}
		use("1.0.0", "1.0.0")
		if err := r.install(context.Background(), "v1", "user", false); err != nil {
			t.Fatal(err)
		}
		c, err := managedRuntimeCommand(context.Background(), "codex", "session")
		if err != nil {
			t.Fatal(err)
		}
		stdin, err := c.Cmd.StdinPipe()
		if err != nil || c.Start() != nil {
			t.Fatalf("起受管会话: %v", err)
		}
		// 交互会话（PTY）走同一份受管入口，并同样钉住版本目录直到会话结束。
		termSpec, termPrefix, termPin, err := pinManagedTermLaunch(context.Background(), "codex", AgentSpec{Bin: "codex"})
		if err != nil || termPin == nil || len(termPrefix) != 0 || termSpec.Bin != filepath.Join(r.root, "1.0.0", "bin", "fakecli") {
			t.Fatalf("PTY 应当起受管那份并钉住它：%q %v %v", termSpec.Bin, termPrefix, err)
		}
		for _, v := range []string{"2.0.0", "3.0.0"} {
			use(v, "1.0.0")
			if err := r.install(context.Background(), "up-"+v, "upgrade", false); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := os.Stat(filepath.Join(r.root, "1.0.0", "bin", "fakecli")); err != nil {
			t.Fatal("旧版仍在用，连续升级不能删它")
		}
		_ = stdin.Close()
		_ = c.Wait()
		if err := r.install(context.Background(), "after-exit", "user", false); err != nil {
			t.Fatal(err)
		}
		if _, err := os.Stat(filepath.Join(r.root, "1.0.0", "bin", "fakecli")); err != nil {
			t.Fatal("PTY 会话还开着，旧版不能被回收")
		}
		termPin.release()
		if err := r.install(context.Background(), "after-pty", "user", false); err != nil {
			t.Fatal(err)
		}
		if got := r.versionDirs(); len(got) != 2 || got[0] != "3.0.0" || got[1] != "2.0.0" {
			t.Fatalf("引用释放后只留锁定版本与紧随其后的一版：%v", got)
		}

		// 不低于 minVersion：照常起已装的 3.0.0，用到时在后台装 4.0.0。
		use("4.0.0", "2.0.0")
		r.start(context.Background())
		if err := prepareManagedLaunch(context.Background(), "codex"); err != nil {
			t.Fatal(err)
		}
		if out := launchVersion(t); out != "fakecli 3.0.0" {
			t.Fatalf("不低于 minVersion 时应当照常起旧版：%q", out)
		}
		deadline := time.Now().Add(10 * time.Second)
		for _, ok := r.lockedDir(); !ok && time.Now().Before(deadline); _, ok = r.lockedDir() {
			time.Sleep(20 * time.Millisecond)
		}
		r.single.Lock()   // 等后台更新收尾，再换锁定记录
		r.single.Unlock() //nolint:staticcheck // SA2001：只为等后台更新放手
		if _, ok := r.lockedDir(); !ok {
			t.Fatal("用到时更新应当在后台装好 4.0.0")
		}
		// 低于 minVersion：先装 5.0.0 再起。
		use("5.0.0", "5.0.0")
		if err := prepareManagedLaunch(context.Background(), "codex"); err != nil {
			t.Fatal(err)
		}
		if out := launchVersion(t); out != "fakecli 5.0.0" {
			t.Fatalf("低于 minVersion 时应当先装再起：%q", out)
		}
	})

	// 来源：没有受管标记时，哪怕盘上有完整的旧版本目录，用的也是用户自己装的那份；安装失败不影响它。
	t.Run("install_source", func(t *testing.T) {
		t.Setenv("HOME", t.TempDir())
		bin := t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "codex"), []byte("#!/bin/sh\necho codex-cli 0.1.0\n"), 0o755); err != nil {
			t.Fatal(err)
		}
		t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
		selfBefore, err := os.ReadFile(filepath.Join(bin, "codex"))
		if err != nil {
			t.Fatal(err)
		}
		seed := newFakeVendorRuntime(t, installLock(t, "fakecli-1.2.3.tar.gz", digest, size, "1.2.3"))
		seed.download = &fakeDownloader{file: archive}
		if err := seed.install(context.Background(), "seed", "user", false); err != nil {
			t.Fatal(err)
		}
		if err := os.Remove(seed.markerPath()); err != nil {
			t.Fatal(err)
		}
		r := newAgentVendorRuntime("codex", seed.lock, seed.root)
		agentVendorMu.Lock()
		agentVendorRuntimes["codex\x00"+seed.root] = r
		agentVendorMu.Unlock()
		for _, step := range []string{"no-marker", "after-failed-install"} {
			info := probeOneAgent(context.Background(), "codex", []string{"codex"})
			if info.InstallSource != wire.AgentInstallSourceSelf || info.Path != filepath.Join(bin, "codex") || info.InstallState == wire.AgentInstallStateReady {
				t.Fatalf("%s：应当用自己装的那份：source=%q path=%q state=%q", step, info.InstallSource, info.Path, info.InstallState)
			}
			r.lock.Version, r.download = "9.0.0", &fakeDownloader{fail: &runtimedl.Error{Reason: wire.AgentInstallReasonDownload}}
			_ = r.install(context.Background(), "fail-"+step, "user", false)
		}
		// 点了「改用云鸢维护的版本」且装成功：来源翻成受管、新开的对话起受管那份，用户自己装的那份文件不变。
		r.lock, r.download = seed.lock, &fakeDownloader{file: archive}
		if err := r.install(context.Background(), "switch-to-managed", "user", false); err != nil {
			t.Fatalf("自己装的那家点安装应当装出受管的一份: %v", err)
		}
		managedBin := filepath.Join(r.root, "1.2.3", "bin", "fakecli")
		if info := probeOneAgent(context.Background(), "codex", []string{"codex"}); info.InstallSource != wire.AgentInstallSourceManaged || info.Path != managedBin {
			t.Fatalf("装好之后应当用受管那份：source=%q path=%q", info.InstallSource, info.Path)
		}
		if out := launchVersion(t); out != "fakecli 1.2.3" {
			t.Fatalf("新开对话应当起受管那份：%q", out)
		}
		// 登录检查起的也是受管那份：它没有配置里的程序路径，不能因此报「没装」。
		t.Setenv("CODEX_HOME", t.TempDir())
		t.Setenv("OPENAI_API_KEY", "kite-test-fixture")
		hi := newAgentSayHiService(&Config{}).get(context.Background(), wire.AgentSayHiRequest{
			ReqID: "hi", MachineID: "m", Agent: "codex", Vendor: "codex", ScheduleDate: "2026-01-02",
		})
		if hi.Status != wire.AgentSayHiStatusSucceeded {
			t.Fatalf("受管 codex 的登录检查：%q %q", hi.Status, hi.ErrorCode)
		}
		if got, err := os.ReadFile(filepath.Join(bin, "codex")); err != nil || !bytes.Equal(got, selfBefore) {
			t.Fatalf("用户自己装的那份文件必须不变：%v", err)
		}
	})
}

// launchVersion 经产品的启动入口起一次受管 codex 的 --version。
func launchVersion(t *testing.T) string {
	t.Helper()
	c, err := managedRuntimeCommand(context.Background(), "codex", "--version")
	if err != nil {
		t.Fatal(err)
	}
	out, err := c.Output()
	if err != nil {
		t.Fatal(err)
	}
	return strings.TrimSpace(string(out))
}

func TestNPMTreeUpgradeReusesUnchanged(t *testing.T) {
	agentStoreEnabled.Store(true)
	t.Cleanup(func() { agentStoreEnabled.Store(false) })
	raw, err := os.ReadFile("testdata/copilot-1.0.106.package-lock.json")
	if err != nil {
		t.Fatal(err)
	}
	old, _ := npmFixture(t, "copilot", raw)
	if err := old.install(context.Background(), "first", "user", false); err != nil {
		t.Fatal(err)
	}
	first, _, _ := old.selected()
	current, _ := npmFixture(t, "copilot")
	current.root = old.root
	known := map[string]bool{}
	for _, pkg := range old.lock.TreePackages(old.platform()) {
		known[pkg.Integrity] = true
	}
	if err := current.install(context.Background(), "second", "user", false); err != nil {
		t.Fatal(err)
	}
	next, _, _ := current.selected()
	downloader, _ := current.newDownload(runtimedl.Options{})
	reused, changed := 0, 0
	for _, pkg := range current.lock.TreePackages(current.platform()) {
		id, _ := runtimeNPMObjectID(pkg.Integrity)
		calls := downloader.(*runtimeTestDownload).counts[id]
		if known[pkg.Integrity] {
			reused++
			one, e1 := os.Stat(filepath.Join(first, pkg.Path, "data.txt"))
			two, e2 := os.Stat(filepath.Join(next, pkg.Path, "data.txt"))
			if calls != 0 || e1 != nil || e2 != nil || !os.SameFile(one, two) {
				t.Fatalf("unchanged package %s calls=%d errors=%v/%v", pkg.Path, calls, e1, e2)
			}
		} else {
			changed++
			if calls != 1 {
				t.Fatalf("changed package %s calls=%d", pkg.Path, calls)
			}
		}
	}
	if old.lock.Version != "1.0.106" || current.lock.Version != "1.0.107" || reused == 0 || changed == 0 || current.snapshotInfo().Download.Mode != wire.UpdateDownloadDelta {
		t.Fatal("real lock upgrade did not exercise reuse and replacement")
	}
}
