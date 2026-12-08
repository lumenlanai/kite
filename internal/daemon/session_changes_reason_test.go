//go:build !windows

package daemon

import (
	"context"
	"net"
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/wire"
)

// file.stat 的 reason：不存在 / 工作目录外 / 目录 / 没权限 / 特殊文件分得开。
func TestStatPaths_Reason(t *testing.T) {
	if os.Geteuid() == 0 {
		t.Fatal("这条用例要在非 root 账号下跑：root 不受目录权限限制，测不出 denied")
	}
	root := t.TempDir()
	other := t.TempDir()
	if err := os.WriteFile(filepath.Join(root, "a.txt"), []byte("a"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(root, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	locked := filepath.Join(root, "locked")
	if err := os.Mkdir(locked, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(locked, "f.txt"), []byte("f"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(locked, 0); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.Chmod(locked, 0o755) })
	if err := syscall.Mkfifo(filepath.Join(root, "pipe"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(other, "x.txt"), []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	paths := []string{
		filepath.Join(root, "a.txt"),
		filepath.Join(root, "gone.txt"),
		filepath.Join(other, "x.txt"),
		filepath.Join(root, "sub"),
		filepath.Join(locked, "f.txt"),
		filepath.Join(root, "pipe"),
		"../escape.txt",
	}
	got, err := statPathsInRoot(root, nil, paths)
	if err != nil {
		t.Fatal(err)
	}
	want := []wire.FileStatEntry{
		{Path: paths[0], Exists: true, Kind: wire.FileStatKindFile, RelPath: "a.txt", Size: 1},
		{Path: paths[1], Reason: wire.FileStatReasonMissing},
		{Path: paths[2], Reason: wire.FileStatReasonOutside},
		{Path: paths[3], Exists: true, Kind: wire.FileStatKindDir, RelPath: "sub"},
		{Path: paths[4], Reason: wire.FileStatReasonDenied},
		{Path: paths[5], Reason: wire.FileStatReasonNotFile},
		{Path: paths[6], Reason: wire.FileStatReasonOutside},
	}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("%s: got %#v; want %#v", paths[i], got[i], want[i])
		}
	}
}

func TestFileStatFindsAgentOwnFiles(t *testing.T) {
	const oldID = "931f7203-0000-4000-8000-000000000001"
	const newID = "931f7203-0000-4000-8000-000000000002"
	const otherID = "931f7203-0000-4000-8000-000000000003"
	home, workspace, otherWorkspace := t.TempDir(), t.TempDir(), t.TempDir()
	t.Setenv("HOME", home)
	brain := filepath.Join(home, ".gemini", "antigravity-cli", "brain")
	agentRoot := filepath.Join(brain, oldID)
	plan := filepath.Join(agentRoot, "plan.md")
	hidden := filepath.Join(agentRoot, ".system_generated", "logs", "transcript.jsonl")
	other := filepath.Join(brain, otherID, "plan.md")
	escape := filepath.Join(agentRoot, "escape.md")
	for _, name := range []string{plan, hidden, other} {
		if err := os.MkdirAll(filepath.Dir(name), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(name, []byte("plan"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(other, escape); err != nil {
		t.Fatal(err)
	}
	sup, sink := hardeningSup(t)
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	client, server := net.Pipe()
	defer client.Close()
	defer server.Close()
	nativeID := oldID
	peer := acp.NewPeer(server, server, func(_ context.Context, req acp.Request) (any, *acp.Error) {
		switch req.Method {
		case "initialize":
			return map[string]any{"protocolVersion": 1}, nil
		case "session/new":
			result := dshConfigResult{SessionID: nativeID}
			nativeID = newID
			return result, nil
		default:
			return nil, &acp.Error{Code: -32601}
		}
	}, nil)
	s := newACPSession(dshOptions{
		SessionID: "s-stat-ACP", Workspace: workspace, Agent: "antigravity", Vendor: "antigravity",
		LedgerDir: sup.deliveryDir("s-stat-ACP"), Emit: sink.emit, Peer: acp.NewPeer(client, client, nil, nil),
	})
	go func() { _ = peer.Serve(ctx) }()
	go func() { _ = s.peer.Serve(ctx) }()
	if err := s.handshake(ctx, ""); err != nil {
		t.Fatal(err)
	}
	sup.sessions[s.id] = s
	hermes := newACPSession(dshOptions{SessionID: "s-stat-hermes", Workspace: workspace, Agent: "hermes", Vendor: "hermes"})
	hermes.agentID = oldID
	sup.sessions[hermes.id] = hermes
	link := &RelayLink{sup: sup, ctx: ctx, log: zap.NewNop(), send: make(chan wire.Frame, 4)}
	stat := func(sessionID, root string, policy *wire.WorkspacePolicy, paths ...string) []wire.FileStatEntry {
		t.Helper()
		f, err := wire.NewFrame(wire.TypeFileStatRequest, wire.FileStatRequest{
			ReqID: "stat", SessionID: sessionID, Root: root, Paths: paths, WorkspacePolicy: policy,
		})
		if err != nil {
			t.Fatal(err)
		}
		link.dispatch(f)
		select {
		case result := <-link.send:
			var got wire.FileStatResponse
			if result.Type != wire.TypeFileStatResponse || result.Decode(&got) != nil || got.Status != wire.FileStatusOK || len(got.Entries) != len(paths) {
				t.Fatalf("unexpected file.stat response: %+v", got)
			}
			return got.Entries
		case <-ctx.Done():
			t.Fatal("file.stat response timed out")
			return nil
		}
	}
	exists := func(entries []wire.FileStatEntry) {
		t.Helper()
		for _, got := range entries {
			if !got.Exists || got.Kind != wire.FileStatKindFile || got.Root != agentRoot || got.RelPath != "plan.md" {
				t.Errorf("own artifact did not resolve: %+v", got)
			}
		}
	}
	outside := func(entries []wire.FileStatEntry) {
		t.Helper()
		for _, got := range entries {
			if got.Exists || got.Root != "" || got.Reason != wire.FileStatReasonOutside {
				t.Errorf("unexpected artifact exposure: %+v", got)
			}
		}
	}
	exists(stat(s.id, workspace, nil, plan, "~/.gemini/antigravity-cli/brain/"+oldID+"/plan.md"))
	outside(stat(s.id, workspace, nil, hidden, other, escape))
	outside(stat(s.id, workspace, &wire.WorkspacePolicy{AllowedRoots: []string{workspace}}, plan))
	outside(stat(s.id, otherWorkspace, nil, plan))
	outside(stat(hermes.id, workspace, nil, plan))
	if err := s.Clear(); err != nil {
		t.Fatal(err)
	}
	exists(stat(s.id, workspace, nil, plan))
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	delete(sup.sessions, s.id)
	exists(stat(s.id, workspace, nil, plan))
}
