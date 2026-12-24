package daemon

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

func TestContainerWorkspaceArchive(t *testing.T) {
	// Resolve fixture roots because macOS temporary paths may traverse /var symlinks.
	home, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	workspace, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	cfg := &Config{ContainerMode: true, ContainerID: "dc_archive", ContainerPurpose: "interactive", Agents: []string{"opencode"}, Workspace: workspace}
	for _, file := range []string{".local/share/opencode/opencode.db", ".local/share/opencode/opencode.db-wal", ".local/share/opencode/auth.json"} {
		target := filepath.Join(home, file)
		if err := os.MkdirAll(filepath.Dir(target), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(target, []byte(file), 0600); err != nil {
			t.Fatal(err)
		}
	}
	for _, name := range []string{"result.txt", "hard-source"} {
		if err := os.WriteFile(filepath.Join(workspace, name), []byte("workspace content"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(filepath.Join(home, ".local/share/opencode/auth.json"), filepath.Join(workspace, "symbolic")); err != nil {
		t.Fatal(err)
	}
	if err := os.Link(filepath.Join(workspace, "hard-source"), filepath.Join(workspace, "hard-copy")); err != nil {
		t.Fatal(err)
	}
	link := &RelayLink{cfg: cfg, ctx: context.Background(), log: zap.NewNop(), containerFiles: &containerArchive{}, send: make(chan linkItem, 2)}
	invoke := func(req wire.ContainerSnapshotRequest) wire.ContainerSnapshotResult {
		t.Helper()
		frame, err := wire.NewFrame(wire.TypeContainerSnapshotRequest, req)
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(frame)
		select {
		case result := <-link.send:
			var value wire.ContainerSnapshotResult
			if result.Decode(&value) != nil {
				t.Fatal("bad snapshot response")
			}
			return value
		case <-time.After(5 * time.Second):
			t.Fatal("snapshot frame timed out")
		}
		return wire.ContainerSnapshotResult{}
	}
	defer func() { _ = link.containerFiles.discard() }()
	packed := invoke(wire.ContainerSnapshotRequest{ReqID: "pack", ContainerID: cfg.ContainerID, Op: "pack", Seq: 1})
	if packed.Status != "ok" || packed.Skipped != 3 || packed.Bytes <= 0 {
		t.Fatalf("pack result=%+v", packed)
	}
	data, err := os.ReadFile(link.containerFiles.file)
	if err != nil {
		t.Fatal(err)
	}
	// A failed upload keeps the package, and its cause reaches the relay without the signed address.
	refusal := ""
	storage := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if body, err := io.ReadAll(r.Body); err != nil || !bytes.Equal(body, data) {
			t.Error("a different package was uploaded", err)
		}
		if refusal != "" {
			w.WriteHeader(http.StatusForbidden)
			_, _ = io.WriteString(w, "<Error><Code>"+refusal+"</Code><StringToSign>signed-secret</StringToSign></Error>")
		}
	}))
	link.containerFiles.client = storage.Client()
	for _, step := range []struct{ refusal, code, detail string }{
		{"AccessDenied", "snapshot_upload_failed", "HTTP 403 AccessDenied"},
		{"FileAlreadyExists", "snapshot_upload_exists", "HTTP 403: object already exists"},
		{"offline", "snapshot_upload_failed", "refused"},
		{"", "", ""},
		{"", "snapshot_upload_failed", "no package for this sequence number"},
	} {
		refusal = step.refusal
		target := storage.URL
		if refusal == "offline" {
			target = "https://127.0.0.1:1"
		}
		result := invoke(wire.ContainerSnapshotRequest{ReqID: "upload", ContainerID: cfg.ContainerID, Op: "upload", Seq: 1, URL: target + "/snapshot?Signature=signed-secret", ExpiresAt: time.Now().Add(time.Minute).UnixMilli()})
		if result.Code != step.code || !strings.Contains(result.Detail, step.detail) || strings.Contains(result.Detail, "signed-secret") {
			t.Fatalf("upload %q: %+v", step.refusal, result)
		}
	}
	storage.Close()
	reader, err := gzip.NewReader(bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer reader.Close()
	archive := tar.NewReader(reader)
	names := map[string]bool{}
	for {
		header, err := archive.Next()
		if err == io.EOF {
			break
		}
		if err != nil {
			t.Fatal(err)
		}
		names[header.Name] = true
	}
	for _, name := range []string{"workspace/result.txt", "home/kite/.local/share/opencode/opencode.db", "home/kite/.local/share/opencode/opencode.db-wal"} {
		if !names[name] {
			t.Fatal("persistent file missing", name)
		}
	}
	for _, name := range []string{"workspace/symbolic", "workspace/hard-source", "workspace/hard-copy", "home/kite/.local/share/opencode/auth.json"} {
		if names[name] {
			t.Fatal("excluded file leaked", name)
		}
	}
	var content atomic.Value
	content.Store(data)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { _, _ = w.Write(content.Load().([]byte)) }))
	defer server.Close()
	link.containerFiles.client = server.Client()
	cfg.Workspace, err = filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	restore := func(blob []byte, code string) {
		t.Helper()
		content.Store(blob)
		digest := sha256.Sum256(blob)
		result := invoke(wire.ContainerSnapshotRequest{ReqID: "restore", ContainerID: cfg.ContainerID, Op: "restore", Seq: 1, URL: server.URL, Bytes: int64(len(blob)), SHA256: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Minute).UnixMilli()})
		if code == "" {
			if result.Status != "ok" {
				t.Fatalf("restore=%+v", result)
			}
		} else if result.Status != "error" || result.Code != code {
			t.Fatalf("restore=%+v want %s", result, code)
		}
	}
	restore(data, "")
	if got, err := os.ReadFile(filepath.Join(cfg.Workspace, "result.txt")); err != nil || string(got) != "workspace content" {
		t.Fatal("workspace not restored", err)
	}
	for _, header := range []*tar.Header{{Name: "../escape", Typeflag: tar.TypeReg}, {Name: "/absolute", Typeflag: tar.TypeReg}, {Name: "workspace/link", Typeflag: tar.TypeSymlink, Linkname: "/outside"}, {Name: "workspace/device", Typeflag: tar.TypeChar}, {Name: "unregistered/file", Typeflag: tar.TypeReg}} {
		cfg.Workspace, err = filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		var blob bytes.Buffer
		compressed := gzip.NewWriter(&blob)
		writer := tar.NewWriter(compressed)
		if err := writer.WriteHeader(&tar.Header{Name: "workspace/first.txt", Typeflag: tar.TypeReg, Size: 2, Mode: 0600}); err != nil {
			t.Fatal(err)
		}
		if _, err := writer.Write([]byte("ok")); err != nil {
			t.Fatal(err)
		}
		if err := writer.WriteHeader(header); err != nil {
			t.Fatal(err)
		}
		if err := writer.Close(); err != nil {
			t.Fatal(err)
		}
		if err := compressed.Close(); err != nil {
			t.Fatal(err)
		}
		restore(blob.Bytes(), "snapshot_restore_unsafe")
		entries, err := os.ReadDir(cfg.Workspace)
		if err != nil || len(entries) != 0 {
			t.Fatal("unsafe archive wrote files", entries, err)
		}
	}
	cfg.Workspace, err = filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	content.Store(data)
	for _, mismatch := range []bool{false, true} {
		digest := sha256.Sum256(data)
		req := wire.ContainerSnapshotRequest{ReqID: "mismatch", ContainerID: cfg.ContainerID, Op: "restore", URL: server.URL, Bytes: int64(len(data)), SHA256: hex.EncodeToString(digest[:]), ExpiresAt: time.Now().Add(time.Minute).UnixMilli()}
		if mismatch {
			req.Bytes++
		} else {
			req.SHA256 = hex.EncodeToString(make([]byte, 32))
		}
		if result := invoke(req); result.Code != "snapshot_restore_mismatch" {
			t.Fatal(result)
		}
	}
	// The DSH row excludes both local secret file forms before they can override a rotated key.
	cfg.Agents = []string{"deepseek-harness"}
	if err := os.MkdirAll(filepath.Join(home, ".dsh"), 0700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{".env", ".credentials.yaml", "history.json"} {
		if err := os.WriteFile(filepath.Join(home, ".dsh", name), []byte("fixture"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	packed = invoke(wire.ContainerSnapshotRequest{ReqID: "dsh", ContainerID: cfg.ContainerID, Op: "pack", Seq: 2})
	if packed.Status != "ok" {
		t.Fatal(packed)
	}
	file, err := os.Open(link.containerFiles.file)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	err = containerReadArchive(file, func(h *tar.Header, _ *tar.Reader) error {
		if filepath.Base(h.Name) == ".env" || filepath.Base(h.Name) == ".credentials.yaml" {
			t.Fatal("DSH credential archived")
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestContainerSnapshotRestoresOnlyDSHSessionState(t *testing.T) {
	applyFixtureDeployment(t)
	t.Run("retry keeps new hub", func(t *testing.T) {
		if runtime.GOOS == "windows" {
			t.Skip("fake DSH is a POSIX script")
		}
		root, err := filepath.EvalSymlinks(t.TempDir())
		if err != nil {
			t.Fatal(err)
		}
		t.Setenv("HOME", root)
		t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
		t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(root, "conf", "daemon.conf"))
		pidFile := filepath.Join(root, "holder.pid")
		// 第一次启动：留一个脱离进程组的子进程攥住 stderr 后直接退出，握手失败，杀进程组也收不回它；之后正常应答。
		stub := `#!/usr/bin/env python3
import json, os, subprocess, sys
pid_file = ` + strconv.Quote(pidFile) + `
if not os.path.exists(pid_file):
    holder = subprocess.Popen(["sleep", "60"], stdin=subprocess.DEVNULL, stdout=subprocess.DEVNULL, stderr=sys.stderr, start_new_session=True)
    with open(pid_file, "w") as f:
        f.write(str(holder.pid))
    sys.exit(1)
for line in sys.stdin:
    request = json.loads(line)
    if "id" not in request:
        continue
    reply = {"protocolVersion": 1} if request["method"] == "initialize" else {"sessionId": "native-retry"} if request["method"] == "session/new" else {}
    print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": reply}), flush=True)
`
		script := filepath.Join(root, "fake-dsh")
		if err := os.WriteFile(script, []byte(stub), 0700); err != nil {
			t.Fatal(err)
		}
		t.Setenv(dshBinEnv, script)
		dshManagerMu.Lock()
		previous := dshManagerInst
		dshManagerInst = &dshManager{root: filepath.Join(root, "agents", "dsh"), env: os.Getenv, goos: runtime.GOOS}
		dshManagerMu.Unlock()
		t.Cleanup(func() {
			dshManagerMu.Lock()
			dshManagerInst = previous
			dshManagerMu.Unlock()
		})
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		cfg := &Config{Agents: []string{"deepseek-harness"}, Workspace: filepath.Join(root, "workspace")}
		if err := os.MkdirAll(cfg.Workspace, 0700); err != nil {
			t.Fatal(err)
		}
		core, logs := observer.New(zap.InfoLevel)
		sup := NewProcSupervisor(ctx, cfg, func(wire.Frame) {}, nil, zap.New(core))
		defer sup.CloseAll()
		sup.state = &sessionStateStore{path: filepath.Join(root, "conf", "tui-sessions.json")}
		plugins, err := newDaemonPluginSet([]daemonext.DaemonPlugin{&stubSessionHubPlugin{}})
		if err != nil {
			t.Fatal(err)
		}
		sup.plugins = plugins
		sup.SetMCPEndpoint(filepath.Join(root, "mcp.sock"), script)
		sup.SetMCPIdentities(newMCPIdentityRegistry())
		sup.secretEligible = func(_, _, _ string) bool { return runtime.GOOS == "linux" }
		const sid = "s-dsh-hub-retry"
		meta := sessionMeta{agent: "deepseek", vendor: "deepseek-harness", workspace: cfg.Workspace, permissionMode: "readOnly", keyPlan: runtimePlan(wire.AgentKeySourceLocal, nil),
			appMCPLoaded: true, appMCP: &wire.AppMCPAccess{Hub: &wire.AppMCPHub{ConnectionID: "hub", Endpoint: "https://mcp.lumenlan.com/v1/mcp"}}, appEnv: map[string]string{"LUMENLAN_MCP_TOKEN": "fixture-hub"}}
		if err := sup.spawnACPSession(sid, cfg.AgentSpecFor("deepseek-harness"), meta, false, false); err == nil {
			t.Fatal("first launch should fail its handshake")
		}
		raw, err := os.ReadFile(pidFile)
		if err != nil {
			t.Fatal(err)
		}
		pid, _ := strconv.Atoi(string(raw))
		holder, err := os.FindProcess(pid)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = holder.Kill() }()
		if err := sup.spawnACPSession(sid, cfg.AgentSpecFor("deepseek-harness"), meta, false, false); err != nil {
			t.Fatal(err)
		}
		if ident := sup.mcpIdentities.lookup(sid); runtime.GOOS == "linux" && (ident.SecretEligible() || ident.SecretIneligibleReason() != "permission_mode") {
			t.Fatalf("ACP readOnly 凭据应因权限档拒绝密钥投递，得到 %t, %q", ident.SecretEligible(), ident.SecretIneligibleReason())
		}
		hub := func() bool {
			for _, p := range plugins.hubs {
				if _, ok := p.SessionHub(sid); ok {
					return true
				}
			}
			return false
		}
		if !hub() {
			t.Fatal("retry did not register its hub")
		}
		// 放掉攥着 stderr 的子进程：旧进程的收尾这才跑完（退出日志之后紧跟注销）。
		_ = holder.Kill()
		deadline := time.Now().Add(10 * time.Second)
		for logs.FilterMessage("DSH ACP 进程退出").Len() == 0 && time.Now().Before(deadline) {
			time.Sleep(20 * time.Millisecond)
		}
		if logs.FilterMessage("DSH ACP 进程退出").Len() != 1 {
			t.Fatal("the failed first process never finished its cleanup")
		}
		time.Sleep(300 * time.Millisecond)
		if !hub() {
			t.Fatal("late cleanup of the failed launch released the retry's hub")
		}
	})

	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", root)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(root, "config"))
	t.Setenv("XDG_DATA_HOME", filepath.Join(root, "data"))
	oldDir, newDir := filepath.Join(root, "old-config"), filepath.Join(root, "new-config")
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(oldDir, "daemon.conf"))
	script := filepath.Join(root, "fake-dsh")
	stub := `#!/usr/bin/env python3
import json
import sys

for line in sys.stdin:
    request = json.loads(line)
    if "id" not in request:
        continue
    method = request["method"]
    if method == "initialize":
        reply = {"protocolVersion": 1}
    elif method == "session/new":
        reply = {"sessionId": "native-snapshot-fixture"}
    elif method == "session/resume":
        if request["params"]["sessionId"] != "native-snapshot-fixture":
            sys.exit(2)
        reply = {"sessionId": request["params"]["sessionId"]}
    else:
        reply = {}
    print(json.dumps({"jsonrpc": "2.0", "id": request["id"], "result": reply}), flush=True)
`
	if err := os.WriteFile(script, []byte(stub), 0700); err != nil {
		t.Fatal(err)
	}
	t.Setenv(dshBinEnv, script)
	dshManagerMu.Lock()
	previous := dshManagerInst
	dshManagerInst = &dshManager{root: filepath.Join(root, "agents", "dsh"), env: os.Getenv, goos: runtime.GOOS}
	dshManagerMu.Unlock()
	t.Cleanup(func() {
		dshManagerMu.Lock()
		dshManagerInst = previous
		dshManagerMu.Unlock()
	})
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	const sid = "s-container-snapshot"
	cfg := &Config{ContainerMode: true, ContainerID: "dc_state", Agents: []string{"deepseek-harness"}, Workspace: filepath.Join(root, "workspace")}
	if err := os.MkdirAll(cfg.Workspace, 0700); err != nil {
		t.Fatal(err)
	}
	old := NewProcSupervisor(ctx, cfg, func(wire.Frame) {}, nil, zap.NewNop())
	old.state = &sessionStateStore{path: filepath.Join(oldDir, "tui-sessions.json")}
	meta := sessionMeta{agent: "deepseek", vendor: "deepseek-harness", workspace: cfg.Workspace, keyPlan: runtimePlan(wire.AgentKeySourceLocal, nil)}
	if err := old.spawnACPSession(sid, cfg.AgentSpecFor("deepseek-harness"), meta, false, false); err != nil {
		t.Fatal(err)
	}
	defer old.CloseAll()
	ledger := old.deliveryDir(sid)
	if ok, _ := old.CheckResumable(sid); ok {
		t.Fatal("running session reported as resumable")
	}
	initial, err := loadDSHState(ledger)
	if err != nil || !initial.ClosedAt.IsZero() || initial.NativeID != "native-snapshot-fixture" {
		t.Fatal("fake ACP session did not begin with an open native record")
	}
	for _, name := range []string{
		filepath.Join(oldDir, "daemon.conf"), filepath.Join(oldDir, "credentials.json"),
		filepath.Join(oldDir, "enroll-code"), filepath.Join(oldDir, "tui-sessions.json"),
		filepath.Join(ledger, "delivery.json"), filepath.Join(root, ".dsh", ".env"),
		filepath.Join(root, ".dsh", ".credentials.yaml"),
	} {
		if err := os.MkdirAll(filepath.Dir(name), 0700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("excluded-fixture-value"), 0600); err != nil {
			t.Fatal(err)
		}
	}
	link := &RelayLink{cfg: cfg, ctx: ctx, sup: old, log: zap.NewNop(), containerFiles: &containerArchive{}, send: make(chan linkItem, 4)}
	defer func() { _ = link.containerFiles.discard() }()
	link.handleContainerSnapshot(wire.ContainerSnapshotRequest{ContainerID: cfg.ContainerID, ReqID: "state-pack", Op: "pack", Seq: 1})
	packedFrame := <-link.send
	var packed wire.ContainerSnapshotResult
	if packedFrame.Decode(&packed) != nil || packed.Status != "ok" {
		t.Fatal("snapshot pack failed", packed.Code)
	}
	ended, err := loadDSHState(ledger)
	if err != nil || ended.ClosedAt.IsZero() || len(old.RunningSessionIDs()) != 0 || !old.draining.Load() {
		t.Fatal("session not closed before packing")
	}
	file, err := os.Open(link.containerFiles.file)
	if err != nil {
		t.Fatal(err)
	}
	defer file.Close()
	want := map[string]bool{
		"kite-state/session-deliveries/" + deliveryDigest(sid) + "/dsh-state.json": false,
		"kite-state/dsh-records/" + safeRecordName(sid) + ".jsonl":                 false,
	}
	err = containerReadArchive(file, func(header *tar.Header, entry *tar.Reader) error {
		if strings.HasPrefix(header.Name, containerStatePrefix) {
			if _, ok := want[header.Name]; !ok || header.Uid != 0 || header.Gid != 0 {
				t.Fatalf("unexpected daemon snapshot entry %q", header.Name)
			}
			want[header.Name] = true
		}
		data, err := io.ReadAll(entry)
		if bytes.Contains(data, []byte("excluded-fixture-value")) {
			t.Fatalf("credential or unrelated file reached archive: %q", header.Name)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	for name, seen := range want {
		if !seen {
			t.Fatalf("allowlisted daemon state missing: %s", name)
		}
	}
	data, err := os.ReadFile(link.containerFiles.file)
	if err != nil {
		t.Fatal(err)
	}
	var content atomic.Value
	content.Store(data)
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = w.Write(content.Load().([]byte))
	}))
	defer server.Close()
	link.containerFiles.client = server.Client()
	restore := func(blob []byte) error {
		content.Store(blob)
		digest := sha256.Sum256(blob)
		return link.containerFiles.restoreWorkspace(ctx, cfg, wire.ContainerSnapshotRequest{
			URL: server.URL, Bytes: int64(len(blob)), SHA256: hex.EncodeToString(digest[:]),
			ExpiresAt: time.Now().Add(time.Minute).UnixMilli(),
		}, newDir)
	}
	if err := restore(data); err != nil {
		t.Fatal(err)
	}
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(newDir, "daemon.conf"))
	fresh := NewProcSupervisor(ctx, cfg, func(wire.Frame) {}, nil, zap.NewNop())
	fresh.state = &sessionStateStore{path: filepath.Join(newDir, "tui-sessions.json")}
	defer fresh.CloseAll()
	if _, err := os.Stat(fresh.state.path); !os.IsNotExist(err) {
		t.Fatal("general daemon session store was restored")
	}
	if ok, reason := fresh.CheckResumable(sid); !ok || reason != "" {
		t.Fatalf("restored DSH state cannot resume: %q", reason)
	}
	if err := fresh.ResumeSession(wire.SessionResume{SessionID: sid, RequestID: "resume-snapshot", RunID: "run-resumed", KeySource: wire.AgentKeySourceLocal}); err != nil {
		t.Fatal(err)
	}
	if restored, ok, err := fresh.dshResumeState(sid); err != nil || !ok || restored.NativeID != initial.NativeID {
		t.Fatal("resume did not use the original native session")
	}

	var blob bytes.Buffer
	compressed := gzip.NewWriter(&blob)
	archive := tar.NewWriter(compressed)
	if err := archive.WriteHeader(&tar.Header{Name: "kite-state/daemon.conf", Typeflag: tar.TypeReg, Mode: 0600}); err != nil {
		t.Fatal(err)
	}
	if err := archive.Close(); err != nil {
		t.Fatal(err)
	}
	if err := compressed.Close(); err != nil {
		t.Fatal(err)
	}
	if err := restore(blob.Bytes()); err == nil || err.Error() != "snapshot_restore_unsafe" {
		t.Fatalf("archive containing a daemon configuration was not refused: %v", err)
	}
	if _, err := os.Stat(filepath.Join(newDir, "daemon.conf")); !os.IsNotExist(err) {
		t.Fatal("forbidden restore wrote a daemon configuration")
	}
}
