package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/lumenlanai/kite/lib/agents"
	"github.com/lumenlanai/kite/lib/runtimedl"
	"github.com/lumenlanai/kite/wire"
)

type runtimeTestDownload struct {
	mu     sync.Mutex
	files  map[string]string
	counts map[string]int
	log    string
	err    error
}

func (d *runtimeTestDownload) Download(ctx context.Context, a runtimedl.Artifact) (string, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.err != nil {
		return "", d.err
	}
	if d.log != "" {
		f, err := os.OpenFile(d.log, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
		if err != nil {
			return "", err
		}
		_, err = f.WriteString(a.SHA256 + "\n")
		closeErr := f.Close()
		if err != nil {
			return "", err
		}
		if closeErr != nil {
			return "", closeErr
		}
	}
	key := a.SHA256
	if key == "" {
		key, _ = runtimeNPMObjectID(a.Integrity)
	}
	d.counts[key]++
	file := d.files[key]
	if file == "" {
		return "", errors.New("fixture archive missing")
	}
	// 真实下载器把入网字节报给 ctx 上的计量器；这里按文件大小模拟（索引已在盘上时真实下载器不入网，不计）。
	if meter, _ := ctx.Value(runtimeDownloadKey{}).(*runtimeDownloadMeter); meter != nil && !strings.HasSuffix(a.Path, "index.json") {
		if st, err := os.Stat(file); err == nil {
			meter.add(st.Size())
		}
	}
	return file, nil
}
func (d *runtimeTestDownload) Reset(string) error                  { return nil }
func (d *runtimeTestDownload) NextRetry(string) (time.Time, error) { return time.Time{}, nil }
func runtimeTestDigest(b []byte) string                            { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

type runtimeTarFile struct {
	name string
	data []byte
	kind byte
	mode int64
}

func runtimeTestTar(t *testing.T, files []runtimeTarFile) []byte {
	t.Helper()
	var b bytes.Buffer
	gz := gzip.NewWriter(&b)
	tw := tar.NewWriter(gz)
	for _, f := range files {
		mode := f.mode
		if mode == 0 {
			mode = 0644
		}
		kind := f.kind
		if kind == 0 {
			kind = tar.TypeReg
		}
		size := int64(len(f.data))
		if kind != tar.TypeReg {
			size = 0
		}
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: mode, Size: size, Typeflag: kind, Linkname: "outside"}); err != nil {
			t.Fatal(err)
		}
		if kind == tar.TypeReg {
			if _, err := tw.Write(f.data); err != nil {
				t.Fatal(err)
			}
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := gz.Close(); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}
func runtimeFixture(t *testing.T) (*dshRuntime, *runtimeTestDownload) {
	t.Helper()
	return runtimeFixtureWithNode(t, nil)
}

func runtimeFixtureWithNode(t *testing.T, node []byte) (*dshRuntime, *runtimeTestDownload) {
	t.Helper()
	applyFixtureDeployment(t)
	base := t.TempDir()
	input := filepath.Join(base, "input")
	if err := os.MkdirAll(input, 0700); err != nil {
		t.Fatal(err)
	}
	readFixture := func(name string) []byte {
		raw, err := os.ReadFile(filepath.Join("testdata", "dnode", name))
		if err != nil {
			t.Fatal(err)
		}
		return raw
	}
	if node == nil {
		node = readFixture("node.fixture.sh")
	}
	nodeArchive := runtimeTestTar(t, []runtimeTarFile{{"node-v24.11.1-linux-x64/bin/node", node, 0, 0755}, {"node-v24.11.1-linux-x64/LICENSE", readFixture("LICENSE.fixture"), 0, 0644}})
	entry := readFixture("entry.fixture.js")
	native := readFixture("native.fixture")
	manifest := runtimeManifest{Files: []runtimeManifestFile{{Path: "node_modules/@deepseek-ai/dsh/lib/bin.js", SHA256: runtimeTestDigest(entry), Size: int64(len(entry)), Mode: 0644}, {Path: "node_modules/native/module.node", SHA256: runtimeTestDigest(native), Size: int64(len(native)), Mode: 0644}}}
	raw, err := json.Marshal(manifest)
	if err != nil {
		t.Fatal(err)
	}
	bundle := runtimeTestTar(t, []runtimeTarFile{{manifest.Files[0].Path, entry, 0, 0644}, {manifest.Files[1].Path, native, 0, 0644}, {".kite-manifest.json", raw, 0, 0644}})
	platform := runtimePlatform(runtime.GOOS, runtime.GOARCH)
	var lock agents.Lock
	dec := json.NewDecoder(bytes.NewReader(readFixture("lock.json")))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&lock); err != nil {
		t.Fatal(err)
	}
	// The stored synthetic lock and the host-specific injected lock must both
	// satisfy N1 validation; no embedded production metadata is used.
	if err := lock.Validate(); err != nil {
		t.Fatal(err)
	}
	n := lock.Node.Platforms["linux-x64"]
	suffix := ".tar.gz"
	if runtime.GOOS == "windows" {
		suffix = ".zip"
	}
	n.File = "node-v" + lock.Node.Version + "-" + platform + suffix
	n.SHA256 = runtimeTestDigest(nodeArchive)
	n.Size = int64(len(nodeArchive))
	lock.Node.Platforms = map[string]agents.Artifact{platform: n}
	bundleMeta := lock.Bundle.Platforms["linux-x64"]
	bundleMeta.File = fmt.Sprintf("dsh-%s-r%d-%s.tar.gz", lock.Version, lock.Bundle.Revision, platform)
	bundleMeta.SHA256 = runtimeTestDigest(bundle)
	bundleMeta.Size = int64(len(bundle))
	bundleMeta.UnpackedSize = int64(len(entry) + len(native) + len(raw))
	bundleMeta.ManifestSHA256 = runtimeTestDigest(raw)
	lock.Bundle.Platforms = map[string]agents.BundleArtifact{platform: bundleMeta}
	gate := lock.Gates["linux-x64"]
	gate.PairID = lock.PairID(platform)
	lock.Gates = map[string]agents.Gate{platform: gate}
	if err := lock.Validate(); err != nil {
		t.Fatal(err)
	}
	m := newManagedDSHManager(filepath.Join(base, "agents", "dsh"), lock)
	r := m.runtime
	r.libcUnsupported = func(context.Context) bool { return false }
	r.free = func(string) (uint64, error) { return ^uint64(0), nil }
	d := &runtimeTestDownload{files: map[string]string{}, counts: map[string]int{}}
	for _, a := range []struct {
		data []byte
		name string
	}{{nodeArchive, "node.tar.gz"}, {bundle, "dsh.tar.gz"}} {
		p := filepath.Join(input, a.name)
		if err := os.WriteFile(p, a.data, 0600); err != nil {
			t.Fatal(err)
		}
		d.files[runtimeTestDigest(a.data)] = p
	}
	r.download = d
	r.healthConfirmed = true
	return r, d
}
func runtimeInstall(t *testing.T, r *dshRuntime) runtimePairRecord {
	t.Helper()
	if err := r.install(context.Background(), "request-test", "user", false); err != nil {
		t.Fatal(err)
	}
	p, _, ok, err := r.selected(true)
	if err != nil || !ok {
		t.Fatalf("installed pair unavailable %v", err)
	}
	return p
}
func runtimeReason(t *testing.T, err error, want string) {
	t.Helper()
	if err == nil || dshInstallReasonOf(err) != want {
		t.Fatalf("reason=%s want=%s err=%v", dshInstallReasonOfOrEmpty(err), want, err)
	}
}

func TestRuntimeInstallFailureBeforeCommitLeavesNoFormalDir(t *testing.T) {
	r, _ := runtimeFixture(t)
	r.beforeCommit = func() error { return errors.New("injected before rename") }
	runtimeReason(t, r.install(context.Background(), "", "user", false), dshReasonSwitchFailed)
	dirs, _ := os.ReadDir(filepath.Join(r.rt, "node"))
	if len(dirs) != 0 {
		t.Fatal("formal directory appeared before rename")
	}
	stale := filepath.Join(r.rt, ".st", "deadbeef", "leftover")
	runtimeTestWrite(t, stale, []byte("partial"))
	r.beforeCommit = nil
	runtimeInstall(t, r)
	if _, err := os.Stat(stale); !os.IsNotExist(err) {
		t.Fatal("stale staging survived next install")
	}
}
func TestRuntimeCommitPairIsAtomic(t *testing.T) {
	r, _ := runtimeFixture(t)
	old := runtimeInstall(t, r)
	path := filepath.Join(r.rt, "pairs", old.PairID+".json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	currentBefore, err := os.ReadFile(filepath.Join(r.rt, "current"))
	if err != nil {
		t.Fatal(err)
	}
	r.beforeRecordSync = func() error { return errors.New("before record fsync") }
	next := old
	next.NodeDir = "not committed"
	if err := r.commitPair(context.Background(), next); err == nil {
		t.Fatal("record failure lost")
	}
	current, _ := os.ReadFile(filepath.Join(r.rt, "current"))
	got, _ := os.ReadFile(path)
	if !bytes.Equal(current, currentBefore) || !bytes.Equal(got, raw) {
		t.Fatal("record/current changed before atomic commit")
	}
	p, _, ok, err := r.selected(true)
	if err != nil || !ok || p.PairID != old.PairID {
		t.Fatalf("old pair unavailable %v", err)
	}
}

// 平台在锁定清单里没有安装包：下载前就如实报不支持，一个字节都不下。
func TestRuntimeUnsupportedBeforeDownload(t *testing.T) {
	fixtureData, err := os.ReadFile(filepath.Join("..", "..", "tools", "dshbundle", "testdata", "index-tree.json"))
	if err != nil {
		t.Fatal(err)
	}
	var fixture struct {
		Entries []struct {
			Path, Content string
			Mode          uint32
		}
		TreeDigest string
	}
	if err := json.Unmarshal(fixtureData, &fixture); err != nil {
		t.Fatal(err)
	}
	entries := make([]runtimeStoreTreeEntry, 0, len(fixture.Entries))
	for _, entry := range fixture.Entries {
		entries = append(entries, runtimeStoreTreeEntry{Path: entry.Path, Mode: entry.Mode, SHA256: runtimeTestDigest([]byte(entry.Content))})
	}
	got, err := runtimeStoreTreeDigest(entries)
	if err != nil || got != fixture.TreeDigest {
		t.Fatalf("tree digest: got %s, want %s: %v", got, fixture.TreeDigest, err)
	}
	seedRoot := t.TempDir()
	seedPath := "node_modules/example/data.txt"
	seedData := []byte("hello\n")
	if err := os.MkdirAll(filepath.Join(seedRoot, "node_modules", "example"), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(seedRoot, filepath.FromSlash(seedPath)), seedData, 0644); err != nil {
		t.Fatal(err)
	}
	record := []runtimeManifestFile{{Path: seedPath, SHA256: runtimeTestDigest(seedData), Size: int64(len(seedData)), Mode: 0644}}
	seedDigest, err := runtimeStoreSeedDigest(seedRoot, "node_modules/example", record)
	wantSeed, _ := runtimeStoreTreeDigest([]runtimeStoreTreeEntry{{Path: "data.txt", Mode: 0644, SHA256: runtimeTestDigest(seedData)}})
	if err != nil || seedDigest != wantSeed {
		t.Fatalf("seed digest: got %s want %s: %v", seedDigest, wantSeed, err)
	}
	if err := os.WriteFile(filepath.Join(seedRoot, filepath.FromSlash(seedPath)), []byte("tampered"), 0644); err != nil {
		t.Fatal(err)
	}
	if _, err := runtimeStoreSeedDigest(seedRoot, "node_modules/example", record); err == nil {
		t.Fatal("modified seed accepted")
	}
	if err := os.WriteFile(filepath.Join(seedRoot, filepath.FromSlash(seedPath)), seedData, 0644); err != nil {
		t.Fatal(err)
	}
	if runtime.GOOS != "windows" {
		link := filepath.Join(seedRoot, "node_modules", "example", "link")
		if err := os.Symlink("data.txt", link); err != nil {
			t.Fatal(err)
		}
		if _, err := runtimeStoreSeedDigest(seedRoot, "node_modules/example", record); err == nil {
			t.Fatal("seed accepted a symbolic link")
		}
		if err := os.Remove(link); err != nil {
			t.Fatal(err)
		}
	}
	store := runtimeStore{root: filepath.Join(seedRoot, "store")}
	storeFile := runtimeStoreFile{Path: "node_modules/example/data.txt", SHA256: runtimeTestDigest(seedData), Mode: 0644}
	if err := store.putFile(filepath.Join(seedRoot, filepath.FromSlash(seedPath)), storeFile); err != nil {
		t.Fatal(err)
	}
	stage := filepath.Join(seedRoot, "stage")
	if err := os.Mkdir(stage, 0700); err != nil {
		t.Fatal(err)
	}
	if err := store.assemble(stage, []runtimeStoreFile{storeFile}); err != nil {
		t.Fatal(err)
	}
	stored, _ := store.filePath(storeFile)
	one, err := os.Stat(stored)
	if err != nil {
		t.Fatal(err)
	}
	two, err := os.Stat(filepath.Join(stage, filepath.FromSlash(storeFile.Path)))
	if err != nil {
		t.Fatal(err)
	}
	if !os.SameFile(one, two) {
		t.Fatal("assembly did not reuse stored inode")
	}
	objectID := runtimeTestDigest([]byte("synthetic object"))
	objectFiles, err := store.importTreeModes(objectID, filepath.Join(seedRoot, "node_modules", "example"), map[string]uint32{"data.txt": 0755})
	if err != nil || len(objectFiles) != 1 {
		t.Fatalf("import object: %+v %v", objectFiles, err)
	}
	objectFiles, err = store.readObject(objectID)
	if err != nil || len(objectFiles) != 1 || objectFiles[0].SHA256 != runtimeTestDigest(seedData) || objectFiles[0].Mode != 0755 {
		t.Fatalf("read object: %+v %v", objectFiles, err)
	}
	storeFile.Path = "../escape"
	if err := store.assemble(stage, []runtimeStoreFile{storeFile}); err == nil {
		t.Fatal("assembly accepted traversal")
	}
	indexRaw := []byte(fmt.Sprintf(`{"version":1,"bundleSha256":%q,"manifestSha256":%q,"objects":[{"path":".","sha256":%q,"size":1,"treeDigest":%q}]}`, runtimeTestDigest(seedData), runtimeTestDigest(seedData), runtimeTestDigest(seedData), runtimeTestDigest(seedData)))
	if _, err := runtimeReadIndex(indexRaw); err != nil {
		t.Fatalf("valid index rejected: %v", err)
	}
	indexRaw = bytes.Replace(indexRaw, []byte(`"version":1`), []byte(`"version":2`), 1)
	if _, err := runtimeReadIndex(indexRaw); !errors.Is(err, errRuntimeIndexVersion) {
		t.Fatalf("unsupported index version: %v", err)
	}
	r, d := runtimeFixture(t)
	delete(r.manager.lock.Bundle.Platforms, r.platform)
	runtimeReason(t, r.install(context.Background(), "", "user", false), wire.AgentInstallReasonUnsupported)
	if r.info().Platform != "not_verified" || len(d.counts) != 0 {
		t.Fatal("platform gate")
	}
}

// 真机门回执不再是安装的前提：清单里回执为空，照样按锁定的哈希装。
// 曾因回执被清空，在所有平台都拒装新版 DeepSeek。
func TestRuntimeInstallsWithoutGateReceipts(t *testing.T) {
	r, _ := runtimeFixture(t)
	r.manager.lock.Gates = nil
	err := r.install(context.Background(), "", "user", false)
	if err != nil && r.info().Reason == wire.AgentInstallReasonUnsupported {
		t.Fatalf("empty gate receipts must not block install: %v (%s)", err, r.info().Platform)
	}
}
func TestRuntimeMuslBeforeDownload(t *testing.T) {
	r, d := runtimeFixture(t)
	r.libcUnsupported = func(context.Context) bool { return true }
	runtimeReason(t, r.install(context.Background(), "", "user", false), wire.AgentInstallReasonUnsupported)
	if r.info().Platform != "libc" || len(d.counts) != 0 {
		t.Fatal("musl platform preflight")
	}
}
func TestRuntimeUninstallKeepsUserData(t *testing.T) {
	root := t.TempDir()
	legacy := filepath.Join(root, "agents", "dsh")
	home := filepath.Join(root, "user-data")
	runtimeTestWrite(t, filepath.Join(legacy, "old-prefix"), []byte("old"))
	runtimeTestWrite(t, filepath.Join(root, "agents", "rt", "node", "file"), []byte("node"))
	runtimeTestWrite(t, filepath.Join(home, "session"), []byte("user"))
	t.Setenv(dshAgentsDirEnv, legacy)
	t.Setenv("DSH_HOME", home)
	if err := uninstallManagedRuntime(); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(root, "agents")); !os.IsNotExist(err) {
		t.Fatal("agents root survived uninstall")
	}
	if _, err := os.Stat(filepath.Join(home, "session")); err != nil {
		t.Fatal("uninstall deleted user data")
	}
}

func TestRuntimeInstallIntegrityAlert(t *testing.T) {
	r, _ := runtimeFixture(t)
	a := r.manager.lock.Node.Platforms[r.platform]
	a.Size = 2
	r.manager.lock.Node.Platforms[r.platform] = a
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = w.Write([]byte("xx")) }))
	defer server.Close()
	r.download = nil
	r.newDownload = func(options runtimedl.Options) (runtimedl.Client, error) {
		options.Source = server.URL + "/"
		options.RootCAs = server.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
		return runtimedl.New(options)
	}
	alerted := false
	r.integrityAlert = func(got *runtimedl.Error) {
		alerted = true
		if got.Source != server.URL+"/" || got.File != r.manager.lock.NodePath(r.platform) || got.Received != 2 {
			t.Fatal("integrity audit context")
		}
	}
	var result wire.AgentInstallResult
	r.result = func(value wire.AgentInstallResult) { result = value }
	runtimeReason(t, r.install(context.Background(), "", "upgrade", false), wire.AgentInstallReasonIntegrity)
	if !alerted || result.RequestID == "" || result.Trigger != "upgrade" || result.Bytes != 4 || r.info().Download == nil || r.info().Download.Bytes != 4 {
		t.Fatalf("integrity result %+v alert=%v", result, alerted)
	}
}

func TestRuntimeStoreUpgradeReusesUnchanged(t *testing.T) {
	check := func(err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
	}
	r, dl := runtimeFixture(t)
	old := runtimeInstall(t, r)
	if done := r.info().Plan; done == nil || done.DownloadBytes != 0 {
		t.Fatalf("first install did not clear pending plan: %+v", done)
	}
	restarted := newDSHRuntime(r.manager)
	if p := restarted.info().Plan; p == nil || p.DownloadBytes != 0 || p.DiskBytes != 0 {
		t.Fatalf("restart on installed locked pair reported pending plan: %+v", p)
	}
	agentStoreEnabled.Store(true)
	t.Cleanup(func() { agentStoreEnabled.Store(false) })
	l := r.manager.lock
	l.Bundle.Revision++
	entry, err := os.ReadFile(runtimeDSHEntry(old.DSHDir))
	check(err)
	entry = append(entry, []byte("\n// changed package\n")...)
	native, err := os.ReadFile(filepath.Join(old.DSHDir, "node_modules/native/module.node"))
	check(err)
	manifest := runtimeManifest{Files: []runtimeManifestFile{{Path: "node_modules/@deepseek-ai/dsh/lib/bin.js", SHA256: runtimeTestDigest(entry), Size: int64(len(entry)), Mode: 0644}, {Path: "node_modules/native/module.node", SHA256: runtimeTestDigest(native), Size: int64(len(native)), Mode: 0644}}}
	raw, err := json.Marshal(manifest)
	check(err)
	bundle := runtimeTestTar(t, []runtimeTarFile{{manifest.Files[0].Path, entry, 0, 0644}, {manifest.Files[1].Path, native, 0, 0644}, {".kite-manifest.json", raw, 0, 0644}})
	b := l.Bundle.Platforms[r.platform]
	b.SHA256 = runtimeTestDigest(bundle)
	b.ManifestSHA256 = runtimeTestDigest(raw)
	b.Size = int64(len(bundle))
	b.UnpackedSize = int64(len(entry) + len(native) + len(raw))
	l.Bundle.Platforms[r.platform] = b
	idx := runtimeIndex{Version: 1, BundleSHA256: b.SHA256, ManifestSHA256: b.ManifestSHA256}
	add := func(path, name string, data []byte) string {
		tgz := runtimeTestTar(t, []runtimeTarFile{{name, data, 0, 0644}})
		sha := runtimeTestDigest(tgz)
		file := filepath.Join(t.TempDir(), "object")
		check(os.WriteFile(file, tgz, 0600))
		dl.files[sha] = file
		digest, err := runtimeStoreTreeDigest([]runtimeStoreTreeEntry{{Path: name, SHA256: runtimeTestDigest(data), Mode: 0644}})
		check(err)
		idx.Objects = append(idx.Objects, runtimeIndexObject{Path: path, SHA256: sha, TreeDigest: digest, Size: int64(len(tgz))})
		return sha
	}
	add(".", ".kite-manifest.json", raw)
	add("node_modules/@deepseek-ai/dsh", "lib/bin.js", entry)
	unchanged := add("node_modules/native", "module.node", native)
	indexRaw, err := json.Marshal(idx)
	check(err)
	indexSHA := runtimeTestDigest(indexRaw)
	indexFile := filepath.Join(t.TempDir(), "index")
	check(os.WriteFile(indexFile, indexRaw, 0600))
	dl.files[indexSHA] = indexFile
	l.BundleIndex = map[string]agents.IndexArtifact{r.platform: {File: "index.json", SHA256: indexSHA, Size: int64(len(indexRaw))}}
	r.manager.lock = l
	r.newDownload = func(runtimedl.Options) (runtimedl.Client, error) { return dl, nil }
	// 容器模式（团队版工作空间）连上后不向运行环境源取索引，也不能装：只用镜像自带的。
	containerImageAgents.Store(true)
	r.refreshStorePlan()
	_, containerErr := r.client()
	containerImageAgents.Store(false)
	if dl.counts[indexSHA] != 0 || containerErr == nil {
		t.Fatalf("container mode reached the runtime source: counts=%v err=%v", dl.counts, containerErr)
	}
	r.refreshStorePlan()
	plan := r.info().Plan
	// 判据 C1：分包下载期间进度要走起来（总量 = 计划要下载的字节，已下载量单调、不超过总量）。
	var seen []wire.AgentInstallProgress
	r.manager.setOnChange(func() {
		if p := r.info().Progress; p != nil {
			seen = append(seen, *p)
		}
	})
	next := runtimeInstall(t, r)
	r.manager.setOnChange(nil)
	if done := r.info().Plan; done == nil || done.DownloadBytes != 0 || done.DiskBytes != 0 {
		t.Fatalf("installed locked pair still reports pending plan: %+v", done)
	}
	wantTotal := idx.Objects[0].Size + idx.Objects[1].Size
	midway, last := false, int64(0)
	for _, p := range seen {
		if p.TotalBytes != wantTotal || p.DoneBytes < last {
			t.Fatalf("progress sequence %+v", seen)
		}
		midway = midway || (p.DoneBytes > 0 && p.DoneBytes < wantTotal)
		last = p.DoneBytes
	}
	if final := r.info().Progress; !midway || final == nil || final.DoneBytes != wantTotal || final.TotalBytes != wantTotal {
		t.Fatalf("progress midway=%v final=%+v seen=%+v", midway, final, seen)
	}
	one, err := os.Stat(filepath.Join(old.DSHDir, "node_modules/native/module.node"))
	check(err)
	two, err := os.Stat(filepath.Join(next.DSHDir, "node_modules/native/module.node"))
	check(err)
	if !os.SameFile(one, two) || dl.counts[unchanged] != 0 || dl.counts[b.SHA256] != 0 || plan.DownloadBytes != idx.Objects[0].Size+idx.Objects[1].Size {
		t.Fatalf("unchanged package was not reused: counts=%v", dl.counts)
	}
	if !checkRuntimeComplete(next.DSHDir, b.SHA256, true) {
		t.Fatal("assembled bundle is not complete")
	}
	r.manager.lock.Bundle.Revision++
	delete(dl.files, idx.Objects[0].SHA256)
	store, err := r.store()
	check(err)
	record, _ := store.objectPath(idx.Objects[0].SHA256)
	check(os.Remove(record))
	full := filepath.Join(t.TempDir(), "bundle")
	check(os.WriteFile(full, bundle, 0600))
	dl.files[b.SHA256] = full
	runtimeInstall(t, r)
	if dl.counts[b.SHA256] != 1 {
		t.Fatal("missing object did not fall back to full bundle")
	}
}
