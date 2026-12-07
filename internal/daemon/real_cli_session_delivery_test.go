//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/zap"
	"go.uber.org/zap/zapcore"

	"github.com/lumenlanai/kite/ext/daemonext"
	"github.com/lumenlanai/kite/wire"
)

// Resume a Claude Code conversation and verify that the first input reaches the resumed process.
func TestRealCLIClaudeResumeWithText(t *testing.T) {
	requireRealCLI(t)
	if os.Getenv("KITE_REAL_CLI_FIRST_TURN_TOOLS") == "1" {
		t.Run("resume_first_turn_tools_ready", func(t *testing.T) { runRealFirstTurnTools(t, true, false) })
		t.Run("first_turn_tools_not_ready", func(t *testing.T) { runRealFirstTurnTools(t, true, true) })
		return
	}
	log, logPath := realDeliveryLogger(t, "c21-resume.log", "c21-resume-claude-code.log")
	r := startRealDeliveryRigWith(t, "claude-code", log, nil)
	ev := &realEvidence{}
	defer ev.flush(t, "c21-resume-claude-code")
	sid := r.sid

	// 先聊一句，让会话落下可恢复的记录。
	if res := r.deliver("rs-0", "只回复两个字母：OK", 120*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("准备阶段那一句应 written：%+v\n%s", res, r.screen())
	}
	if _, ok := r.waitPaired("rs-0", 240*time.Second); !ok {
		t.Fatalf("准备阶段那一句没有被处理\n%s", r.screen())
	}
	waitRealIdle(t, r, 240*time.Second)

	closeRealDeliveryForResume(t, r)

	// relay 确认 session.started 的那一刻送话：恢复带话的时序。
	var (
		resumeRes wire.TermDelivered
		resumeMu  sync.Mutex
		resumed   = make(chan struct{})
	)
	r.sup.SetSessionStartedBarrier(func(_ context.Context, frame wire.Frame, _ time.Duration) error {
		var started wire.SessionStarted
		if err := frame.Decode(&started); err != nil {
			return err
		}
		go func() {
			res := r.deliverTo(started.SessionID, "rs-1", "只回复两个字母：RS", 120*time.Second)
			resumeMu.Lock()
			resumeRes = res
			resumeMu.Unlock()
			close(resumed)
		}()
		return nil
	})
	r.sup.SetSessionStartedResolvers(func(string) {}, func(string) {})
	// 恢复帧一到，读循环同步记「在起」，再放 goroutine 去恢复（与 relaylink 的分派一致）。
	settle := r.sup.markStarting(sid)
	go func() {
		defer settle()
		if err := r.sup.ResumeSession(wire.SessionResume{SessionID: sid}); err != nil {
			t.Errorf("恢复失败：%v", err)
		}
	}()

	select {
	case <-resumed:
	case <-time.After(180 * time.Second):
		t.Fatalf("恢复后的话一直没送出\n%s", r.screen())
	}
	resumeMu.Lock()
	res := resumeRes
	resumeMu.Unlock()
	ev.put("resume.deliver", res)
	if res.Outcome != wire.DeliverWritten && res.Outcome != wire.DeliverDelivered {
		t.Fatalf("恢复后的话应 written / delivered：%+v\n%s", res, r.screen())
	}
	ps, _ := r.sup.reviewInjectTarget(sid)
	if ps == nil {
		t.Fatal("恢复后会话没有登记")
	}
	r.ps = ps
	t.Cleanup(func() { _ = ps.ForceKill() })
	if _, ok := r.waitPaired("rs-1", 240*time.Second); !ok {
		t.Fatalf("恢复后的话没有被智能体处理（没配对到记录）：%+v\n%s", r.results("rs-1"), r.screen())
	}
	for _, fr := range r.results("rs-1") {
		if fr.Outcome == wire.DeliverFailed || fr.Outcome == wire.DeliverNotConfirmed {
			t.Fatalf("恢复后的话出现 %s/%s：%+v", fr.Outcome, fr.Reason, r.results("rs-1"))
		}
	}
	ev.put("log", logPath)
	waitRealIdle(t, r, 240*time.Second)
}

func closeRealDeliveryForResume(t *testing.T, r *realDeliveryRig) {
	t.Helper()
	_ = r.ps.Close()
	modelStopPollContext(t, t.Context(), time.Minute, func() bool {
		rec, ok := r.sup.state.get(r.sid)
		return ok && rec.Ended && recordResumable(rec)
	})
}

func TestRealCLICodexNewSessionThreeMessages(t *testing.T) {
	requireRealCLI(t)
	runRealCLINewSessionDelivery(t, "codex")
}

func realDeliveryLogger(t *testing.T, tempName, evidenceName string) (*zap.Logger, string) {
	t.Helper()
	logPath := filepath.Join(t.TempDir(), tempName)
	if dir := os.Getenv("KITE_REAL_EVIDENCE_DIR"); dir != "" {
		logPath = filepath.Join(dir, evidenceName)
	}
	f, err := os.Create(logPath)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = f.Close() })
	cfg := zap.NewDevelopmentEncoderConfig()
	cfg.TimeKey = "t"
	cfg.EncodeTime = zapcore.ISO8601TimeEncoder
	return zap.New(zapcore.NewCore(zapcore.NewConsoleEncoder(cfg), zapcore.AddSync(f), zapcore.InfoLevel)), logPath
}

func runRealCLINewSessionDelivery(t *testing.T, vendor string) {
	name := "c21-" + vendor + ".log"
	log, logPath := realDeliveryLogger(t, name, name)
	var (
		first   wire.TermDelivered
		firstMu sync.Mutex
		firstOK = make(chan struct{})
	)
	r := startRealDeliveryRigWith(t, vendor, log, func(r *realDeliveryRig) {
		r.sup.SetSessionStartedBarrier(func(_ context.Context, frame wire.Frame, _ time.Duration) error {
			var started wire.SessionStarted
			if err := frame.Decode(&started); err != nil {
				return err
			}
			// relay 已应用 session.started：网页立刻发首句。daemon 此刻还没登记会话，投递要在窗口里等、登记后写。
			go func() {
				res := r.deliverTo(started.SessionID, "c21-1", "请用命令行执行 python3 -c \"import time; time.sleep(20)\"，执行完回复 ONE", 120*time.Second)
				firstMu.Lock()
				first = res
				firstMu.Unlock()
				close(firstOK)
			}()
			return nil
		})
		r.sup.SetSessionStartedResolvers(func(string) {}, func(string) {})
	})
	ev := &realEvidence{}
	defer ev.flush(t, "c21-"+vendor)

	select {
	case <-firstOK:
	case <-time.After(150 * time.Second):
		t.Fatalf("首句在启动窗口里一直没送出\n%s", r.screen())
	}
	firstMu.Lock()
	ev.put("first", first)
	if first.Outcome != wire.DeliverWritten && first.Outcome != wire.DeliverDelivered {
		t.Fatalf("首句应 written / delivered：%+v\n%s", first, r.screen())
	}
	firstMu.Unlock()

	// 第二、三条：智能体正忙着第一条。
	for _, id := range []string{"c21-2", "c21-3"} {
		res := r.deliver(id, "只回复一个词："+strings.ToUpper(id)+"-OK", 120*time.Second)
		ev.put(id+".deliver", res)
		if res.Outcome != wire.DeliverWritten && res.Outcome != wire.DeliverDelivered {
			t.Fatalf("%s 应 written / delivered：%+v\n%s", id, res, r.screen())
		}
	}
	for _, id := range []string{"c21-1", "c21-2", "c21-3"} {
		if _, ok := r.waitPaired(id, 240*time.Second); !ok {
			t.Fatalf("%s 没有等到被处理（delivered）：%+v\n%s", id, r.results(id), r.screen())
		}
	}
	// 第二、第三条消息在当前轮忙时发送，按各 CLI 的接收语义断言：
	//   Claude Code：先交进它自己的排队（written / native_queued），轮到时再 delivered；
	//   Codex 0.166：忙时回车直接并进当前这一轮（steer），一次 delivered，不经排队。
	// 旧断言要求 delivered/queued，那是网页侧代排的旧形态，两家都已不走。
	for _, id := range []string{"c21-2", "c21-3"} {
		queued := false
		for _, fr := range r.results(id) {
			if fr.Outcome == wire.DeliverNotConfirmed {
				t.Fatalf("%s 出现 not_confirmed：%+v", id, r.results(id))
			}
			if fr.Reason == "queued" || (fr.Outcome == wire.DeliverWritten && fr.Reason == "native_queued") {
				queued = true
			}
		}
		ev.put(id+".queuedSeen", queued)
		if vendor == "claude-code" && !queued {
			t.Errorf("%s 在 Claude 忙时应先进它自己的排队再 delivered：%+v", id, r.results(id))
		}
	}
	for _, id := range []string{"c21-1", "c21-2", "c21-3"} {
		if n := countDeliveredPairs(r, id); n != 1 {
			t.Errorf("%s 配对了 %d 次（应恰好一次）", id, n)
		}
	}
	ev.put("log", logPath)
	waitRealIdle(t, r, 240*time.Second)
}

// Verify delivery at session startup and through the CLI's queue, or exercise first-turn tool discovery.
func TestRealCLIClaudeNewSessionThreeMessages(t *testing.T) {
	requireRealCLI(t)
	if os.Getenv("KITE_REAL_CLI_FIRST_TURN_TOOLS") == "1" {
		t.Run("first_turn_tools_ready", func(t *testing.T) { runRealFirstTurnTools(t, false, false) })
		return
	}
	runRealCLINewSessionDelivery(t, "claude-code")
}

type firstTurnToolHub struct {
	stubSessionHubPlugin
	mockDelegate
	t      *testing.T
	called atomic.Bool
}

func (h *firstTurnToolHub) SessionHub(string) (daemonext.SessionToolHub, bool) {
	return h, true
}

func (*firstTurnToolHub) InitializeMeta() map[string]any { return nil }
func (h *firstTurnToolHub) daemonPluginsRef() *daemonPluginSet {
	return assembleDaemonPlugins([]daemonext.DaemonPlugin{h})
}
func (*firstTurnToolHub) Instructions(context.Context, daemonext.HubLocal, string) string {
	return "Use get_skill to retrieve the fixture instructions."
}
func (*firstTurnToolHub) ToolsList(ctx context.Context, local daemonext.HubLocal) []json.RawMessage {
	return append(local.Tools(ctx), json.RawMessage(`{"name":"get_skill","description":"Read a product skill","inputSchema":{"type":"object","properties":{"product":{"type":"string"}}}}`))
}
func (h *firstTurnToolHub) ToolsCall(_ context.Context, _ daemonext.HubLocal, name string, _ json.RawMessage) json.RawMessage {
	h.t.Logf("tools/call %s at %d", name, time.Now().UnixMilli())
	h.called.Store(name == "get_skill")
	return json.RawMessage(`{"content":[{"type":"text","text":"fixture skill result"}]}`)
}

func runRealFirstTurnTools(t *testing.T, resume, late bool) {
	t.Helper()
	modelStopRealCLI(t, "claude")
	home := t.TempDir()
	if evidence := os.Getenv("KITE_REAL_EVIDENCE_DIR"); evidence != "" && os.Getenv("CLAUDE_CODE_OAUTH_TOKEN") == "" {
		home = filepath.Join(evidence, "home")
	}
	t.Setenv("HOME", home)
	t.Setenv("CLAUDE_CONFIG_DIR", filepath.Join(home, "claude"))
	root := t.TempDir()
	t.Setenv("KITE_REAL_CLI_ISOLATED_ROOT", root)
	t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(root, "daemon.json"))
	delay, err := time.ParseDuration(os.Getenv("KITE_REAL_TOOLS_DELAY"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { mcpToolsListDelayForTest.Store(0) })
	prompt := "First call mcp__lumenlan__get_skill with product kite, then reply with its result."
	if late {
		prompt = "Do not use tools. Reply with C4_LATE."
	}
	log := zap.New(zapcore.NewCore(zapcore.NewJSONEncoder(zap.NewProductionEncoderConfig()), zapcore.Lock(os.Stdout), zap.InfoLevel))
	hub := &firstTurnToolHub{t: t}
	r := startRealDeliveryRigWith(t, "claude-code", log, func(r *realDeliveryRig) {
		modelStopWriteClaudeConfig(t, home, r.ws)
		r.actionRole, r.initialPrompt = wire.ActionRoleWorker, prompt
		if resume {
			r.initialPrompt = "Do not use tools. Reply with PRIME."
		} else {
			mcpToolsListDelayForTest.Store(int64(delay))
		}
		ep, err := startMCPEndpoint(r.sup.ctx, hub, log)
		if err != nil {
			t.Fatal(err)
		}
		r.sup.SetMCPEndpoint(ep.socketPath, r.sup.daemonBin)
		r.sup.SetMCPIdentities(ep.identities)
	})
	if resume {
		waitRealIdle(t, r, 30*time.Second)
		closeRealDeliveryForResume(t, r)
		hub.called.Store(false)
		mcpToolsListDelayForTest.Store(int64(delay))
		if err := r.sup.ResumeSession(wire.SessionResume{SessionID: r.sid}); err != nil {
			t.Fatal(err)
		}
		r.ps, _ = r.sup.reviewInjectTarget(r.sid)
		t.Cleanup(func() { _ = r.ps.ForceKill() })
		_ = r.deliver("first-turn", prompt, 20*time.Second)
	}
	waitRealIdle(t, r, 30*time.Second)
	r.mu.Lock()
	notices, noticeAt := r.unapplied, r.unappliedAt
	r.mu.Unlock()
	if !late && len(notices) == 0 && hub.called.Load() {
		return
	}
	want := wire.UnappliedDetail{Code: "kite_tools", Reason: "not_ready_first_turn"}
	if !late || len(notices) != 1 || len(notices[0].UnappliedDetails) != 1 || notices[0].UnappliedDetails[0] != want {
		t.Fatalf("first turn did not reach the expected tool outcome: notices=%+v\n%s", notices, r.screen())
	}
	t.Logf("session.unapplied %s at %d", want.Reason, noticeAt)
	_ = r.deliver("continued", "Do not use tools. Reply with C4_FOLLOW.", 20*time.Second)
	if _, ok := r.waitPaired("continued", 20*time.Second); !ok {
		t.Fatal("conversation did not continue after the tool notice")
	}
}
