package daemon

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"testing"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

// 默认信任工作目录（用户 11-04 定）：只登记这一个目录、只动这一个字段，其它原样保留。
func TestEnsureClaudeWorkspaceTrustRegistersOnlyThatFolder(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上不登记（Claude 的目录写法没核实）")
	}
	root := t.TempDir()
	home := filepath.Join(root, "home")
	ws := filepath.Join(home, "proj")
	if err := os.MkdirAll(ws, 0o755); err != nil {
		t.Fatal(err)
	}
	ws, _ = filepath.EvalSymlinks(ws)
	state := filepath.Join(home, ".claude.json")
	orig := `{"oauthAccount":{"emailAddress":"x"},"numStartups":12,"projects":{"/other":{"allowedTools":["Bash"],"hasTrustDialogAccepted":false}}}`
	if err := os.WriteFile(state, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}

	keys := claudeTrustKeys(ws, home)
	if len(keys) != 1 || keys[0] != ws {
		t.Fatalf("keys = %v", keys)
	}
	changed, err := ensureClaudeWorkspaceTrust(state, keys)
	if err != nil || !changed {
		t.Fatalf("first: changed=%v err=%v", changed, err)
	}
	var got struct {
		OAuth       map[string]any            `json:"oauthAccount"`
		NumStartups int                       `json:"numStartups"`
		Projects    map[string]map[string]any `json:"projects"`
	}
	raw, _ := os.ReadFile(state)
	if err := json.Unmarshal(raw, &got); err != nil {
		t.Fatal(err)
	}
	if got.OAuth["emailAddress"] != "x" || got.NumStartups != 12 {
		t.Fatalf("other fields not preserved: %s", raw)
	}
	if got.Projects["/other"]["hasTrustDialogAccepted"] != false || got.Projects["/other"]["allowedTools"] == nil {
		t.Fatalf("other project touched: %s", raw)
	}
	if got.Projects[ws]["hasTrustDialogAccepted"] != true {
		t.Fatalf("workspace not trusted: %s", raw)
	}
	if info, _ := os.Stat(state); info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v", info.Mode().Perm())
	}

	// 已登记：不再写（不跟 Claude 抢这个文件）。
	before, _ := os.Stat(state)
	changed, err = ensureClaudeWorkspaceTrust(state, keys)
	if err != nil || changed {
		t.Fatalf("second: changed=%v err=%v", changed, err)
	}
	if after, _ := os.Stat(state); !after.ModTime().Equal(before.ModTime()) {
		t.Fatal("rewrote an already-trusted folder")
	}
	left, _ := filepath.Glob(filepath.Join(home, ".claude.json.tmp.kite.*"))
	if len(left) != 0 {
		t.Fatalf("temp files left: %v", left)
	}
}

func TestClaudeTrustKeysNeverBroadens(t *testing.T) {
	if runtime.GOOS == "windows" {
		t.Skip("Windows 上不登记")
	}
	home := t.TempDir()
	for name, ws := range map[string]string{"home": home, "root": "/", "empty": "", "missing": filepath.Join(home, "nope")} {
		if keys := claudeTrustKeys(ws, home); len(keys) != 0 {
			t.Fatalf("%s: keys = %v, want none", name, keys)
		}
	}
	// 符号链接进来的目录：两种写法都登记，Claude 用哪种都认得到。
	real := filepath.Join(home, "real")
	if err := os.Mkdir(real, 0o755); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(home, "link")
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	resolved, _ := filepath.EvalSymlinks(real)
	keys := claudeTrustKeys(link, home)
	if len(keys) != 2 || keys[0] != link || keys[1] != resolved {
		t.Fatalf("symlink keys = %v", keys)
	}
}

func TestEnsureClaudeWorkspaceTrustSkipsWhenParentTrusted(t *testing.T) {
	dir := t.TempDir()
	state := filepath.Join(dir, ".claude.json")
	orig := `{"projects":{"/srv/work":{"hasTrustDialogAccepted":true}}}`
	if err := os.WriteFile(state, []byte(orig), 0o600); err != nil {
		t.Fatal(err)
	}
	changed, err := ensureClaudeWorkspaceTrust(state, []string{"/srv/work/a/b"})
	if err != nil || changed {
		t.Fatalf("changed=%v err=%v", changed, err)
	}
	if raw, _ := os.ReadFile(state); string(raw) != orig {
		t.Fatalf("file rewritten: %s", raw)
	}
}

func TestEnsureClaudeWorkspaceTrustMissingStateIsNotCreated(t *testing.T) {
	state := filepath.Join(t.TempDir(), ".claude.json")
	_, err := ensureClaudeWorkspaceTrust(state, []string{"/x/y"})
	if !errors.Is(err, errClaudeStateMissing) {
		t.Fatalf("err = %v", err)
	}
	if _, statErr := os.Stat(state); !os.IsNotExist(statErr) {
		t.Fatal("created a state file Claude never wrote")
	}
}

// 在 git 仓库里，仓库外的上级信任 Claude 不认：这时仍要登记（真机核实：仓库根之上信任照样弹）。
func TestEnsureClaudeWorkspaceTrustParentAboveRepoDoesNotCount(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	sub := filepath.Join(repo, "sub")
	if err := os.MkdirAll(filepath.Join(repo, ".git"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	state := filepath.Join(root, ".claude.json")
	write := func(trusted string) {
		t.Helper()
		raw, _ := json.Marshal(map[string]any{"projects": map[string]any{trusted: map[string]any{"hasTrustDialogAccepted": true}}})
		if err := os.WriteFile(state, raw, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	write(root)
	if changed, err := ensureClaudeWorkspaceTrust(state, []string{sub}); err != nil || !changed {
		t.Fatalf("above repo root: changed=%v err=%v, want registered", changed, err)
	}
	write(repo)
	if changed, err := ensureClaudeWorkspaceTrust(state, []string{sub}); err != nil || changed {
		t.Fatalf("repo root trusted: changed=%v err=%v, want skipped", changed, err)
	}
}

// 「信任此目录」只在会话启动、首次输入框就绪之前识别，且只认本家登记过的画面。
func TestWorkspaceTrustAlertOnlyBeforeComposerReady(t *testing.T) {
	const claudeTrust = "Do you trust the files in this folder?\r\n❯ 1. Yes, I trust this folder\r\n  2. No, exit\r\n"
	const claudeComposer = "────────────────\r\n❯ \r\n────────────────\r\n"
	sup := NewProcSupervisor(t.Context(), &Config{}, func(wire.Frame) {}, nil, zap.NewNop())
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	start := func(vendor string) *ptySession {
		ps := newPTYSession(sup, "s-trust-"+vendor, ttySpecFor(vendor), "", &promptWriteRecorder{}, 100, 30)
		t.Cleanup(func() { closeFixtureEmulator(ps) })
		ps.convVendor = vendor
		sup.mu.Lock()
		sup.sessions[ps.sessionID] = ps
		sup.sessMeta[ps.sessionID] = sessionMeta{agent: vendor, vendor: vendor}
		sup.mu.Unlock()
		return ps
	}
	show := func(ps *ptySession, screen string) bool {
		filter := newSecretOutputFilter(ps.sessionID, 0)
		ps.emitOutput(filter.Filter([]byte("\x1b[2J\x1b[H"+screen), "test").Join(filter.Flush("test")))
		return ps.workspaceTrustAlert.Load()
	}
	claude := start("claude-code")
	if !show(claude, claudeTrust) || !show(start("pi"), "Trust project folder?\r\n") {
		t.Fatal("a registered startup trust screen was not reported")
	}
	if show(claude, claudeComposer) || show(claude, claudeTrust+claudeComposer) {
		t.Fatal("trust words after the composer was ready were reported")
	}
	if show(start("codex"), claudeTrust) {
		t.Fatal("trust words on another agent's screen were reported")
	}
}
