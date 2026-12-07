//go:build !windows

package daemon

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// waitTurnDone 轮询到最近一轮收束；期间每 interval 调一次 each。
func (r *realDeliveryRig) waitTurnDone(timeout, interval time.Duration, each func(wire.ConvSnapshot)) wire.ConvSnapshot {
	r.t.Helper()
	var result wire.ConvSnapshot
	if realCLIWait(r.t, r.ps, timeout, interval, func() bool {
		result = r.convSnap()
		if each != nil {
			each(result)
		}
		st := turnState(result)
		return st != "" && st != wire.ConvTurnRunning
	}) {
		return result
	}
	r.t.Fatalf("等了 %v 这一轮还没收束；终端现场：\n%s", timeout, r.screen())
	return result
}

func (r *realDeliveryRig) convSnap() wire.ConvSnapshot {
	return r.ps.conversationSnapshot(wire.ConvSnapshotRequest{SessionID: r.sid})
}

func turnState(s wire.ConvSnapshot) string {
	state := ""
	for _, it := range s.Items {
		if it.Kind == wire.ConvKindTurn {
			state = it.State
		}
	}
	return state
}

// T6d：Codex。命令开始执行之后到完成项落盘之前，每 250 ms 取样一次都至少有一行在跑（调用 / 后台命令单位），
// 完成后只剩一条正式命令、进行中层为空。
func TestRealCLICodexLiveForegroundCommand(t *testing.T) {
	requireRealCLI(t)
	runRealCodexLive(t, "Run the shell command `sleep 12` and then say done.")
}

func runRealCodexLive(t *testing.T, prompt string) {
	r := startRealLiveRig(t, "codex")
	if res := r.deliver("live-codex-1", prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}
	var first time.Time
	var gaps []time.Duration
	var sawProc bool
	final := r.waitTurnDone(240*time.Second, 250*time.Millisecond, func(s wire.ConvSnapshot) {
		now := time.Now()
		live := liveActions(s)
		cmdDone := false
		for _, a := range formalActionsOf(s, "") {
			if a.ActionKind == wire.ConvActionCommand && a.State == wire.ConvActionDone {
				cmdDone = true
			}
		}
		for _, a := range live {
			if strings.Contains(a.ID, ":proc:") {
				sawProc = true
			}
		}
		if len(live) > 0 && first.IsZero() {
			first = now
		}
		// 命令（≥10 s）还没完成、轮还在跑、且已经见到过在跑行之后又空了 → 记一个空档
		if !first.IsZero() && !cmdDone && len(live) == 0 && turnState(s) == wire.ConvTurnRunning && now.Sub(first) > 500*time.Millisecond {
			gaps = append(gaps, now.Sub(first))
		}
	})
	if first.IsZero() {
		t.Fatalf("命令执行期间快照里一直没有在跑行；终端现场：\n%s", r.screen())
	}
	cmds := 0
	for _, a := range formalActionsOf(final, "") {
		if a.ActionKind == wire.ConvActionCommand {
			cmds++
			if first.UnixMilli()-a.StartedAt > 2000 {
				t.Fatalf("命令开始 %d ms 后才出现在跑行（要求 ≤ 2000）", first.UnixMilli()-a.StartedAt)
			}
		}
	}
	if cmds == 0 {
		t.Fatalf("结束后应有一条正式命令")
	}
	if len(liveActions(final)) != 0 {
		t.Fatalf("结束后进行中层应空：%+v", liveActions(final))
	}
	// 脚本没把返回打出来（no_return_printed）时按 I12 退化，允许出现空档；其余形态不允许。
	if len(gaps) > 0 && sawProc {
		t.Fatalf("有后台命令行却仍出现空档：%v", gaps)
	}
	t.Logf("sawProc=%v gaps=%v", sawProc, gaps)
}

func liveActions(s wire.ConvSnapshot) []wire.ConvItem {
	if s.Live == nil {
		return nil
	}
	return s.Live.Actions
}

// startRealLiveRig 在真机夹具上补一条与生产同样的本机 socket 端点：没有它，钩子进程连不上 daemon，工具信号都是丢的。
func startRealLiveRig(t *testing.T, vendor string) *realDeliveryRig {
	t.Helper()
	return startRealLiveRigMode(t, vendor, "")
}

// startRealLiveRigMode 同上，并指定权限档（T6f 要"默认档"才会弹确认）。
func startRealLiveRigMode(t *testing.T, vendor string, mode wire.PermissionMode) *realDeliveryRig {
	return startRealLiveRigObserved(t, vendor, mode, nil)
}

type liveSignalTiming struct {
	Signal     convproj.ToolSignal `json:"signal"`
	ReceivedAt int64               `json:"receivedAt"`
	AppliedAt  int64               `json:"appliedAt"`
}

func startRealLiveRigObserved(t *testing.T, vendor string, mode wire.PermissionMode, observe func(liveSignalTiming)) *realDeliveryRig {
	t.Helper()
	return startRealDeliveryRigWith(t, vendor, nil, func(r *realDeliveryRig) {
		r.permissionMode = mode
		isolateMCPSocketDir(t)
		ctx, cancel := context.WithCancel(context.Background())
		t.Cleanup(cancel)
		ep, err := startMCPEndpoint(ctx, &liveToolDelegate{mockDelegate: &mockDelegate{}, sup: r.sup, observe: observe}, zap.NewNop())
		if err != nil {
			t.Fatal(err)
		}
		r.sup.SetMCPEndpoint(ep.socketPath, r.sup.daemonBin)
		r.sup.SetMCPIdentities(ep.identities)
	})
}

// liveToolDelegate 把本机 socket 收到的工具信号交给 supervisor，与 RelayLink 的做法一致。
type liveToolDelegate struct {
	*mockDelegate
	sup     *ProcSupervisor
	observe func(liveSignalTiming)
}

func (d *liveToolDelegate) observeToolSignal(sessionID string, sig convproj.ToolSignal) {
	received := time.Now().UnixMilli()
	d.sup.observeToolSignal(sessionID, sig)
	if d.observe != nil {
		d.observe(liveSignalTiming{Signal: sig, ReceivedAt: received, AppliedAt: time.Now().UnixMilli()})
	}
}

func formalActionsOf(s wire.ConvSnapshot, tool string) []wire.ConvItem {
	var out []wire.ConvItem
	for _, it := range s.Items {
		if it.Kind == wire.ConvKindAction && (tool == "" || it.Tool == tool) {
			out = append(out, it)
		}
	}
	return out
}

// 让出转后台再轮询的形态：模型自行决定调用方式，只断言覆盖连续，不强求哪一种单位。
func TestRealCLICodexLiveBackgroundCommand(t *testing.T) {
	requireRealCLI(t)
	runRealCodexLive(t, "Start the shell command `sleep 25` using exec_command with yield_time_ms set to 3000, then poll it with write_stdin until it finishes, then say done.")
}

// T6e：Read 一个不存在的文件 → PostToolUseFailure → 进行中条目置失败，记录落盘后正式行为失败态、进行中层为空。
func TestRealCLIClaudeLiveToolFailure(t *testing.T) {
	requireRealCLI(t)
	clearClaudeEnv(t)
	r := startRealLiveRig(t, "claude-code")
	missing := filepath.Join(r.ws, "no-such-file.txt")
	// 同 T6a：失败的 Read 之后同一条回复里还在生成长内容，记录才会晚写，进行中的失败行才有机会被看见。
	out := filepath.Join(r.ws, "story.txt")
	prompt := "In a single reply, first call the Read tool on " + missing + ", and in that same reply then call the Write tool to create " + out +
		" containing a story of at least 300 lines, each line a different sentence. Do not call any other tool, and do not explain beforehand."
	if res := r.deliver("live-fail-1", prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}
	var sawFailed bool
	seen := map[string]bool{}
	final := r.waitTurnDone(180*time.Second, 20*time.Millisecond, func(s wire.ConvSnapshot) {
		for _, a := range liveActions(s) {
			seen[a.Tool+"/"+a.State] = true
			if a.Tool == "Read" && a.State == wire.ConvActionFailed {
				sawFailed = true
			}
		}
	})
	if !sawFailed {
		t.Fatalf("没在进行中层里见到置为失败的 Read（见过的进行中状态 %v；最终条目 %+v）；终端现场：\n%s", seen, formalActionsOf(final, ""), r.screen())
	}
	reads := formalActionsOf(final, "Read")
	if len(reads) != 1 || reads[0].State != wire.ConvActionFailed {
		t.Fatalf("记录落盘后应是一行失败的 Read：%+v", reads)
	}
	if len(liveActions(final)) != 0 {
		t.Fatalf("结束后进行中层应空：%+v", liveActions(final))
	}
}

func clearClaudeEnv(t *testing.T) {
	t.Helper()
	for _, kv := range os.Environ() {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(k, "CLAUDE_CODE_") || k == "CLAUDECODE" {
			prev := os.Getenv(k)
			_ = os.Unsetenv(k)
			t.Cleanup(func() { _ = os.Setenv(k, prev) })
		}
	}
}

// T6a：一条回复里先 Read、再生成一个很长的 Write。Claude 要等整条回复生成完才写记录，
// Read 在记录里晚很多才出现——但从它开始执行起，快照里就该有这一行（进行中、Provisional）。
func TestRealCLIClaudeLiveToolDuringLongGeneration(t *testing.T) {
	requireRealCLI(t)
	clearClaudeEnv(t)
	var timingMu sync.Mutex
	var timings []liveSignalTiming
	r := startRealLiveRigObserved(t, "claude-code", "", func(timing liveSignalTiming) {
		if timing.Signal.ToolName == "Read" {
			timingMu.Lock()
			timings = append(timings, timing)
			timingMu.Unlock()
		}
	})
	ev := &realEvidence{}
	defer ev.flush(t, "live-claude-long-generation")

	src := filepath.Join(r.ws, "notes.txt")
	if err := os.WriteFile(src, []byte("alpha\nbeta\ngamma\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	out := filepath.Join(r.ws, "story.txt")
	prompt := "In a single reply, first call the Read tool on " + src + ", and in that same reply then call the Write tool to create " + out +
		" containing a story of at least 300 lines, each line a different sentence. Do not call any other tool, and do not explain beforehand."
	deliverBegin := time.Now().UnixMilli()
	if res := r.deliver("live-1", prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}

	deliverReturned := time.Now().UnixMilli()

	var sawLive wire.ConvItem
	var liveWhileNoFormal bool
	var firstLiveAt time.Time // 记录里还没有它时，快照里第一次出现这一行的时刻
	var outputSince int64
	final := r.waitTurnDone(240*time.Second, 50*time.Millisecond, func(s wire.ConvSnapshot) {
		for _, a := range liveActions(s) {
			if a.Tool != "Read" {
				continue
			}
			if !a.Provisional || (a.State != wire.ConvActionRunning && a.State != wire.ConvActionDone) {
				t.Fatalf("进行中的 Read 形态不对：%+v", a)
			}
			if len(formalActionsOf(s, "Read")) == 0 {
				if !liveWhileNoFormal {
					firstLiveAt = time.Now()
				}
				liveWhileNoFormal = true
				sawLive = a
			}
		}
		if s.Live != nil && s.Live.OutputSince > outputSince {
			outputSince = s.Live.OutputSince
		}
	})
	ev.put("sawLive", sawLive)
	ev.put("final.items", final.Items)
	if !liveWhileNoFormal {
		t.Fatalf("长生成期间快照里一直没有进行中的 Read（正式层里也还没有它）；终端现场：\n%s", r.screen())
	}
	reads := formalActionsOf(final, "Read")
	if len(reads) != 1 {
		t.Fatalf("结束后 Read 应只剩一行正式条目：%d\n%+v", len(reads), reads)
	}
	if reads[0].Provisional {
		t.Fatalf("正式条目不该带 provisional：%+v", reads[0])
	}
	if reads[0].ID != sawLive.ID {
		t.Fatalf("进行中与正式行应是同一个编号：%s vs %s", sawLive.ID, reads[0].ID)
	}
	// 工具开始到快照里可见 ≤ 2 s（C31）：以记录里这一条 tool_use 自己的时间戳为起点（与 T1 回放、Codex 同口径），
	// 终点是读回的快照里第一次出现这一行。
	if reads[0].StartedAt == 0 {
		t.Fatalf("正式行没有开始时刻：%+v", reads[0])
	}
	lag := firstLiveAt.UnixMilli() - reads[0].StartedAt
	t.Logf("Read 开始 → 快照可见 %d ms", lag)
	timingMu.Lock()
	trace := append([]liveSignalTiming(nil), timings...)
	timingMu.Unlock()
	timing := map[string]any{"formalStartedAt": reads[0].StartedAt, "firstSnapshotAt": firstLiveAt.UnixMilli(), "deliverBegin": deliverBegin, "deliverReturned": deliverReturned, "readSignals": trace, "totalMs": lag}
	ev.put("timing", timing)
	ev.put("readToVisibleMs", lag) // preserve failed attempts as well as passes
	rawTiming, _ := json.Marshal(timing)
	t.Logf("Read visibility timing: %s", rawTiming)
	if lag > 2000 {
		t.Fatalf("Read 开始 %d ms 后才出现在快照里（要求 ≤ 2000）", lag)
	}
	ev.put("readToVisibleMs", lag)
	if n := len(liveActions(final)); n != 0 {
		t.Fatalf("结束后进行中层应空：%+v", liveActions(final))
	}
	if outputSince == 0 {
		t.Fatalf("outputSince 应曾非零")
	}
}

func TestRealCLIClaudeLiveDenyLongCommand(t *testing.T) {
	requireRealCLI(t)
	runRealLiveApproval(t, false)
}

func runRealLiveApproval(t *testing.T, approve bool) {
	clearClaudeEnv(t)
	r := startRealLiveRigMode(t, "claude-code", "default")
	ev := &realEvidence{}
	name := "live-claude-deny"
	if approve {
		name = "live-claude-approve"
	}
	defer ev.flush(t, name)

	// 「先 cd 再删相对路径」：Claude Code 静态解不出删除目标，用户的权限档再宽松也得人确认；中间的 sleep 让批准后的执行持续 6 秒。
	if err := os.MkdirAll(filepath.Join(r.ws, "before"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(r.ws, "sub"), 0o755); err != nil {
		t.Fatal(err)
	}
	keep := filepath.Join(r.ws, "before", "keep.txt")
	if err := os.WriteFile(keep, []byte("x"), 0o644); err != nil {
		t.Fatal(err)
	}
	prompt := "Run exactly this one shell command and nothing else, then say done: cd " + filepath.Join(r.ws, "sub") + " && pwd && cd " + r.ws + " && sleep 6 && rm -rf before/*"
	if res := r.deliver("live-appr-1", prompt, 60*time.Second); res.Outcome != wire.DeliverWritten {
		t.Fatalf("提示词没写进去：%+v\n%s", res, r.screen())
	}

	// 等待卡开出；开着期间任何一次取样：进行中层没有这条命令，正式层的 Bash 行必须带 awaitingApproval。
	var card *wire.ConvItem
	end := time.Now().Add(120 * time.Second)
	for card == nil && time.Now().Before(end) {
		s := r.convSnap()
		for _, a := range liveActions(s) {
			if a.Tool == "Bash" && waitingOf(s.Items) != nil && waitingOf(s.Items).State == wire.ConvWaitOpen {
				t.Fatalf("等批准期间进行中层不该有这条命令：%+v", a)
			}
		}
		for _, a := range formalActionsOf(s, "Bash") {
			if w := waitingOf(s.Items); w != nil && w.State == wire.ConvWaitOpen && a.State == wire.ConvActionRunning && !a.AwaitingApproval {
				t.Fatalf("等批准期间正式 running 行必须带 awaitingApproval：%+v", a)
			}
		}
		card = waitingOf(s.Items)
		if card == nil {
			time.Sleep(50 * time.Millisecond)
		}
	}
	if card == nil {
		t.Fatalf("一直没有等待卡；终端现场：\n%s", r.screen())
	}
	ev.put("card.open", card)
	choice := -1
	for _, o := range card.Options {
		if approve && strings.HasPrefix(o.Label, "Yes") && choice < 0 {
			choice = o.Index
		}
		if !approve && o.Label == "No" {
			choice = o.Index
		}
	}
	if choice < 0 {
		t.Fatalf("选项里没有要点的那一项：%+v", card.Options)
	}
	// 卡开着再取样一会儿（覆盖 PreToolUse 先到的那段）
	for i := 0; i < 10; i++ {
		s := r.convSnap()
		for _, a := range liveActions(s) {
			if a.Tool == "Bash" {
				t.Fatalf("卡开着，进行中层不该有 Bash：%+v", a)
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	chosenAt := time.Now()
	if err := r.ps.SelectMenu(card.MenuID, choice); err != nil {
		t.Fatalf("点选项没写进终端：%v\n%s", err, r.screen())
	}

	if approve {
		// 批准后 2 s 内，这条命令以执行中出现（进行中层或正式行）
		var shown time.Duration
		for time.Since(chosenAt) < 2*time.Second+500*time.Millisecond && shown == 0 {
			s := r.convSnap()
			for _, a := range liveActions(s) {
				if a.Tool == "Bash" && a.State == wire.ConvActionRunning {
					shown = time.Since(chosenAt)
				}
			}
			for _, a := range formalActionsOf(s, "Bash") {
				if a.State == wire.ConvActionRunning && !a.AwaitingApproval {
					shown = time.Since(chosenAt)
				}
			}
			time.Sleep(50 * time.Millisecond)
		}
		if shown == 0 || shown > 2*time.Second {
			t.Fatalf("批准后 2 s 内应显示这条命令在跑：%v\n%s", shown, r.screen())
		}
	}

	final := r.waitTurnDone(120*time.Second, 100*time.Millisecond, nil)
	ev.put("final.items", final.Items)
	w := waitingOf(final.Items)
	if w == nil || w.State != wire.ConvWaitAnswered {
		t.Fatalf("卡最终应是「已处理」（answered），不是撤回：%+v", w)
	}
	if approve {
		if w.Answer != "" {
			t.Fatalf("批准的卡不该带拒绝答案：%+v", w)
		}
		bash := formalActionsOf(final, "Bash")
		if len(bash) != 1 || bash[0].State != wire.ConvActionDone || bash[0].AwaitingApproval {
			t.Fatalf("记录落盘后应只剩一行已完成的 Bash：%+v", bash)
		}
		if _, err := os.Stat(keep); err == nil {
			t.Fatalf("批准之后命令应已删掉文件")
		}
	} else {
		if w.Answer != wire.ConvAnswerDenied {
			t.Fatalf("拒绝的卡答案应是已拒绝：%+v", w)
		}
		if _, err := os.Stat(keep); err != nil {
			t.Fatalf("拒绝之后文件应原样还在：%v", err)
		}
	}
	if len(liveActions(final)) != 0 {
		t.Fatalf("结束后进行中层应空：%+v", liveActions(final))
	}
}

// T6f：批准 / 拒绝一条要确认的 6 秒命令（默认权限档）。
func TestRealCLIClaudeLiveApproveLongCommand(t *testing.T) {
	requireRealCLI(t)
	runRealLiveApproval(t, true)
}

// T6b：钩子配成 async 时不进工具的关键路径。同一条 `ls`，工具前钩子睡 1 s：
// 同步写法下，工具后钩子比工具前钩子晚 ≥ 1 s；async 写法下只差工具自己的执行时间（< 500 ms）。
func TestRealCLIClaudeAsyncHookDoesNotBlockTool(t *testing.T) {
	requireRealCLI(t)
	clearClaudeEnv(t)
	bin, ok := resolveAgentBin("claude")
	if !ok {
		t.Skip("CLI not installed: claude")
	}
	gap := func(async bool) time.Duration {
		dir := t.TempDir()
		pre, post := filepath.Join(dir, "pre"), filepath.Join(dir, "post")
		group := func(cmd string) []any {
			h := map[string]any{"type": "command", "command": cmd, "timeout": 5}
			if async {
				h["async"] = true
			}
			return []any{map[string]any{"matcher": "*", "hooks": []any{h}}}
		}
		settings, _ := json.Marshal(map[string]any{"hooks": map[string]any{
			"PreToolUse":  group("date +%s%N > " + pre + "; sleep 1"),
			"PostToolUse": group("date +%s%N > " + post),
		}})
		cmd := exec.Command(bin, "-p", "Run exactly this shell command and nothing else: ls", "--model", "haiku",
			"--settings", string(settings), "--allowedTools", "Bash", "--output-format", "text")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("claude -p 失败：%v\n%s", err, out)
		}
		ms := func(p string) int64 {
			raw, err := os.ReadFile(p)
			if err != nil {
				t.Fatalf("钩子没有执行（async=%v）：%v", async, err)
			}
			n, err := strconv.ParseInt(strings.TrimSpace(string(raw)), 10, 64)
			if err != nil {
				t.Fatal(err)
			}
			return n
		}
		return time.Duration(ms(post) - ms(pre)) // 纳秒
	}
	syncGap, asyncGap := gap(false), gap(true)
	t.Logf("工具前钩子到工具后钩子：同步 %v，async %v", syncGap, asyncGap)
	if syncGap < time.Second {
		t.Fatalf("对照失效：同步钩子睡 1 s，工具后钩子却只晚了 %v", syncGap)
	}
	if asyncGap >= 500*time.Millisecond {
		t.Fatalf("async 钩子不该拖住工具：%v", asyncGap)
	}
}
