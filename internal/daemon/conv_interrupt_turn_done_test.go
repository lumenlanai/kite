package daemon

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/wire"
)

func TestClaudeNativeTurnOpensBeforeStop(t *testing.T) {
	// F-MCP-J3/J4：首轮结束工具仍没列出，报一次 mcp_state(false)、不报「设置没生效」；断线期间列出后，hello.ack 补报 true。
	for _, fixture := range []struct {
		name         string
		listedOffset time.Duration
		timeout      bool
		wantDetached bool
	}{
		{name: "tools_ready_at_submit", listedOffset: -time.Second},
		{name: "tools_ready_before_stop", listedOffset: time.Second},
		{name: "tools_not_listed_at_stop", wantDetached: true},
		{name: "first_turn_deadline", timeout: true, wantDetached: true},
		{name: "stop_without_submit"},
		{name: "subsequent_stop", listedOffset: -time.Second},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			const sid = "s-first-prompt"
			now := time.Now().Add(-3 * time.Second).Truncate(time.Millisecond)
			server := newMCPServer(nil, zap.NewNop())
			identity, key, err := server.identities.issue(sid, false)
			if err != nil {
				t.Fatal(err)
			}
			link := &RelayLink{ctx: t.Context(), cfg: &Config{}, log: zap.NewNop(), workspacePolicyRequired: true}
			var states []bool
			var unapplied int
			sup := NewProcSupervisor(t.Context(), &Config{}, func(f wire.Frame) {
				var state wire.SessionMCPState
				switch {
				case f.Type == wire.TypeSessionUnapplied:
					unapplied++
				case f.Type == wire.TypeSessionMCPState && f.Decode(&state) == nil && state.ToolsAttached != nil:
					states = append(states, *state.ToolsAttached)
					link.emit(f)
				}
			}, nil, zap.NewNop())
			link.sup = sup
			registry := server.identities
			sup.SetMCPIdentities(registry)
			sup.sessions[sid] = &fakeSession{id: sid}
			sup.sessMeta[sid] = sessionMeta{vendor: "claude-code", mcpIdentity: identity}
			if fixture.listedOffset != 0 {
				identity.toolsListedAt.Store(now.Add(fixture.listedOffset).UnixNano())
			}
			if fixture.name != "stop_without_submit" {
				sup.reportTUIOutcome(sid, "claude-code", tuiCompletionRecord{Outcome: "prompt-submit", ObservedAtMs: now.UnixMilli()})
			}
			if len(states) != 0 {
				t.Fatalf("reported tool state %v before the first turn ended", states)
			}
			stop := tuiCompletionRecord{Outcome: "completed", ObservedAtMs: now.Add(2 * time.Second).UnixMilli()}
			if fixture.timeout {
				sup.settleFirstTurnTools(sid, identity, now.Add(firstTurnToolsTimeout).UnixMilli())
			} else {
				sup.reportTUIOutcome(sid, "claude-code", stop)
			}
			if fixture.name == "subsequent_stop" {
				identity.toolsListedAt.Store(0)
				stop.ObservedAtMs++
				sup.reportTUIOutcome(sid, "claude-code", stop)
			}
			if unapplied != 0 {
				t.Fatalf("reported %d unapplied settings for the tool connection", unapplied)
			}
			if !fixture.wantDetached {
				if len(states) != 0 {
					t.Fatalf("reported tool state %v, want none", states)
				}
				return
			}
			if len(states) != 1 || states[0] {
				t.Fatalf("reported tool state %v, want [false]", states)
			}
			// Sample the reconnect hello while disconnected, before tools/list and before installing the new queue.
			if live := sup.liveSessionStates(); len(live) != 1 || live[0].ToolsAttached == nil || *live[0].ToolsAttached {
				t.Fatalf("hello sampled before tools/list should carry toolsAttached=false: %+v", live)
			}
			onListed := registry.onListed
			listed := make(chan struct{})
			registry.onListed = func(ident *mcpIdentity) {
				onListed(ident)
				close(listed)
			}
			client, peer := net.Pipe()
			defer client.Close()
			go serveMCPConn(t.Context(), peer, server)
			if err := client.SetWriteDeadline(time.Now().Add(5 * time.Second)); err != nil {
				t.Fatal(err)
			}
			if _, err := fmt.Fprint(client, helloLine(sid, key), `{"jsonrpc":"2.0","id":1,"method":"tools/list"}`+"\n"); err != nil {
				t.Fatal(err)
			}
			if _, ok := readMCPReply(t, client); !ok {
				t.Fatal("MCP tools/list response did not arrive")
			}
			select {
			case <-listed:
			case <-time.After(5 * time.Second):
				t.Fatal("flushing tools/list did not report the tool state")
			}
			onListed(identity) // 同一状态不重报
			if len(states) != 2 || !states[1] {
				t.Fatalf("reported tool state %v, want [false true]", states)
			}
			link.send = make(chan linkItem, linkSendBuffer)
			ack, err := wire.NewFrame(wire.TypeHelloAck, wire.HelloAck{
				OK: true, Caps: []string{wire.CapDaemonEventAck, wire.CapSessionPluginStateAck},
			})
			if err != nil {
				t.Fatal(err)
			}
			link.dispatch(ack)

			reports := 0
			for len(link.send) > 0 {
				frame := <-link.send
				if frame.Type != wire.TypeSessionMCPState {
					continue
				}
				var state wire.SessionMCPState
				if frame.Decode(&state) != nil || state.SessionID != sid || state.ToolsAttached == nil || !*state.ToolsAttached {
					t.Fatalf("hello.ack emitted a stale or invalid tool state: %+v", frame)
				}
				reports++
			}
			if reports == 0 {
				t.Fatal("hello.ack did not report toolsAttached=true on the ordinary queue")
			}
			if live := sup.liveSessionStates(); len(live) != 1 || live[0].ToolsAttached == nil || !*live[0].ToolsAttached {
				t.Fatalf("daemon snapshot should carry toolsAttached=true: %+v", live)
			}
		})
	}
	for _, mode := range []string{"task_notification", "typed_input", "first_tool_hook", "late_tool_after_stop", "relay_turn_no_double", "held_for_upgrade"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			var mu sync.Mutex
			var frames []wire.Frame
			sup := NewProcSupervisor(ctx, &Config{}, func(f wire.Frame) { mu.Lock(); frames = append(frames, f); mu.Unlock() }, nil, zap.NewNop())
			const sid, run = "s-native", "run-native"
			ps := &ptySession{sessionID: sid, sup: sup}
			ps.configureConv("claude-code")
			sup.sessions[sid], sup.sessMeta[sid] = ps, sessionMeta{vendor: "claude-code"}
			link := &RelayLink{sup: sup, log: zap.NewNop(), send: make(chan linkItem, 128)}
			go func() {
				for {
					select {
					case f := <-link.send:
						mu.Lock()
						frames = append(frames, f.Frame)
						mu.Unlock()
					case <-ctx.Done():
						return
					}
				}
			}()
			sup.SetTurnGenerationCapture(link.peekTUITurnGeneration)
			sup.SetCriticalEmitter(link.emitCritical)
			if err := sup.bindArbiterRun(sid, "claude-code", run, ""); err != nil {
				t.Fatal(err)
			}
			arb := sup.sessionTurnArbiter(sid, "claude-code")
			fixture := "typed"
			if mode == "task_notification" {
				fixture = "bgwake"
			}
			read := func(part string) []byte {
				data, err := os.ReadFile(filepath.Join("..", "..", "internal", "convproj", "testdata", "claude-live", "claude-2.1.322-"+fixture+"."+part+".jsonl"))
				if err != nil {
					t.Fatal(err)
				}
				return data
			}
			var user map[string]any
			for _, line := range bytes.Split(read("lines"), []byte{'\n'}) {
				var row map[string]any
				if json.Unmarshal(line, &row) != nil || row["type"] != "user" {
					continue
				}
				if fixture == "bgwake" && row["turnOrigin"] != "task_notification" || fixture == "typed" && row["turnOrigin"] != "human" {
					continue
				}
				user = row
				break
			}
			if user == nil {
				t.Fatal("recorded native prompt missing")
			}
			prompt := user["promptId"].(string)
			var pre, stop []byte
			for _, line := range bytes.Split(read("hooks"), []byte{'\n'}) {
				var hook struct {
					Prompt string `json:"prompt_id"`
					Event  string `json:"hook_event_name"`
				}
				if json.Unmarshal(line, &hook) != nil || hook.Prompt != prompt {
					continue
				}
				if hook.Event == "PreToolUse" {
					pre = line
				}
				if hook.Event == "Stop" {
					stop = line
				}
			}
			if len(pre) == 0 || len(stop) == 0 {
				t.Fatal("recorded matching hooks missing")
			}
			sig, _, ok := parseToolSignal(bytes.NewReader(pre))
			if !ok || sig.PromptID != prompt {
				t.Fatal("prompt identity lost by hook scanner")
			}
			at := time.Now().Add(time.Second)
			user["timestamp"] = at.UTC().Format(time.RFC3339Nano)
			line, _ := json.Marshal(user)
			feed := func() {
				ps.queueConvLine(nativeLine{Data: line, Start: 0, End: int64(len(line)) + 1})
				ps.flushConvLines(true)
			}
			started := func() []wire.TurnStarted {
				mu.Lock()
				defer mu.Unlock()
				var out []wire.TurnStarted
				for _, f := range frames {
					if f.Type == wire.TypeTurnStarted {
						var s wire.TurnStarted
						_ = f.Decode(&s)
						out = append(out, s)
					}
				}
				return out
			}
			waitStart := func() {
				for end := time.Now().Add(3 * time.Second); len(started()) == 0; time.Sleep(time.Millisecond) {
					if time.Now().After(end) {
						t.Fatal("no turn.started before Stop")
					}
				}
			}
			if mode == "relay_turn_no_double" {
				link.noteTurnStarted(wire.TurnStarted{SessionID: sid, RunID: run, Generation: "relay-g"})
			}
			if mode == "held_for_upgrade" {
				release, idle := arb.holdIdle(run)
				if !idle {
					t.Fatal("not idle")
				}
				sig.ObservedAt = at.UnixMilli()
				sup.observeToolSignal(sid, sig)
				time.Sleep(30 * time.Millisecond)
				if len(started()) != 0 {
					t.Fatal("opened while held")
				}
				release()
			}
			if mode != "first_tool_hook" && mode != "held_for_upgrade" {
				feed()
			}
			if mode == "task_notification" || mode == "typed_input" {
				waitStart()
			}
			sig.ObservedAt = at.Add(time.Millisecond).UnixMilli()
			sup.observeToolSignal(sid, sig)
			if mode != "relay_turn_no_double" {
				waitStart()
			}
			before := started()
			if mode == "relay_turn_no_double" {
				if len(before) != 0 {
					t.Fatal("native duplicate of relay turn")
				}
			} else if len(before) != 1 || !strings.HasPrefix(before[0].Generation, "d:") {
				t.Fatalf("starts=%+v", before)
			}
			record, ok := normalizeVendorOutcome("claude-code", "completed", stop)
			if !ok || record.PromptID != prompt {
				t.Fatal("Stop lost prompt identity")
			}
			record.ObservedAtMs = at.Add(2 * time.Second).UnixMilli()
			if !sup.reportTUIOutcome(sid, "claude-code", record) {
				t.Fatal("Stop rejected")
			}
			var done wire.TurnDone
			for end := time.Now().Add(4 * time.Second); done.Generation == ""; time.Sleep(time.Millisecond) {
				mu.Lock()
				for _, f := range frames {
					if f.Type == wire.TypeTurnDone {
						_ = f.Decode(&done)
					}
				}
				mu.Unlock()
				if time.Now().After(end) {
					t.Fatal("no turn.done")
				}
			}
			want := "relay-g"
			if len(before) > 0 {
				want = before[0].Generation
			}
			if done.Generation != want {
				t.Fatalf("done=%+v want=%s", done, want)
			}
			if mode == "late_tool_after_stop" {
				sig.ObservedAt = at.Add(3 * time.Second).UnixMilli()
				sup.observeToolSignal(sid, sig)
				sig.PromptID, sig.ObservedAt = "different-but-old", at.UnixMilli()
				sup.observeToolSignal(sid, sig)
				time.Sleep(30 * time.Millisecond)
			}
			if got := started(); len(got) != 1 {
				t.Fatalf("duplicate starts=%+v", got)
			}
			mu.Lock()
			n := 0
			for _, f := range frames {
				if f.Type == wire.TypeTurnDone {
					n++
				}
			}
			mu.Unlock()
			if n != 1 {
				t.Fatalf("done count=%d", n)
			}
			arb.mu.Lock()
			closed := len(arb.closedPrompts)
			arb.mu.Unlock()
			if closed != 1 {
				t.Fatalf("one prompt must occupy one closed-history slot, got %d", closed)
			}
		})
	}
	// The Stop hook can be read before the evidence that the same turn began. The completion has taken a
	// generation but is still waiting out arbitration: late evidence must not open a second turn.
	const sid, run, vendor = "s-late-start", "run-late-start", "claude-code"
	type rig struct {
		sup  *ProcSupervisor
		ps   *ptySession
		link *RelayLink
		// loadedAt is after the conversation was attached and before the turn arbiter existed.
		loadedAt int64
		stop     func(text, prompt string, observedAt int64)
		reserved func()
		settle   func()
		expect   func(want ...string)
	}
	started := func(n uint64) string {
		g, _ := wire.DaemonGeneration(sid, n)
		return string(wire.TypeTurnStarted) + " " + g
	}
	done := func(n uint64) string {
		g, _ := wire.DaemonGeneration(sid, n)
		return string(wire.TypeTurnDone) + " " + g
	}
	newRig := func(t *testing.T) rig {
		t.Helper()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
		var mu sync.Mutex
		var turns []string
		// A real link, so its own wiring of the supervisor is what runs.
		link := NewRelayLinkWithProbe(t.Context(), &Config{}, zap.NewNop(), func(context.Context, []string, agentDiscoveryFunc) []wire.AgentInfo { return nil })
		sup := link.sup
		sup.SetCriticalEmitter(func(f wire.Frame) bool {
			var turn struct {
				Generation string `json:"generation"`
			}
			if (f.Type == wire.TypeTurnStarted || f.Type == wire.TypeTurnDone) && f.Decode(&turn) == nil {
				mu.Lock()
				turns = append(turns, string(f.Type)+" "+turn.Generation)
				mu.Unlock()
			}
			return link.emitCritical(f)
		})
		ps := &ptySession{sessionID: sid, sup: sup, tty: ttySpecFor(vendor), be: &promptWriteRecorder{}}
		ps.configureConv(vendor)
		sup.sessions[sid], sup.sessMeta[sid] = ps, sessionMeta{vendor: vendor}
		loadedAt := time.Now().UnixMilli()
		time.Sleep(5 * time.Millisecond)
		if err := sup.bindArbiterRun(sid, vendor, run, ""); err != nil {
			t.Fatal(err)
		}
		return rig{
			sup: sup, ps: ps, link: link, loadedAt: loadedAt,
			// The record is used as the hook scanner builds it: no stable identity, one event per payload.
			stop: func(text, prompt string, observedAt int64) {
				t.Helper()
				record, ok := normalizeVendorOutcome(vendor, "completed", []byte(fmt.Sprintf(
					`{"hook_event_name":"Stop","session_id":"native-late-start","prompt_id":%q,"last_assistant_message":%q}`, prompt, text)))
				record.ObservedAtMs = observedAt
				if !ok || !sup.reportTUIOutcome(sid, vendor, record) {
					t.Fatal("Stop rejected")
				}
			},
			// The generation is on disk once the completion has taken it.
			reserved: func() {
				t.Helper()
				path := filepath.Join(sup.deliveryDir(sid), "turn-generation.json")
				for end := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
					if _, err := os.Stat(path); err == nil {
						return
					}
					if time.Now().After(end) {
						t.Fatal("completion took no generation")
					}
				}
			},
			settle: func() {
				t.Helper()
				// The wait also returns once its limit passes, so count what is still pending.
				if !sup.awaitPendingTUIOutcomes(sid) || sup.pendingTUICompletionCount(sid) != 0 {
					t.Fatal("Stop arbitration did not settle")
				}
			},
			expect: func(want ...string) {
				t.Helper()
				mu.Lock()
				got := strings.Join(turns, "\n")
				mu.Unlock()
				if got != strings.Join(want, "\n") {
					t.Fatalf("turn frames:\n%s\nwant:\n%s", got, strings.Join(want, "\n"))
				}
			},
		}
	}
	assertNoOpenTurn := func(t *testing.T, sup *ProcSupervisor) {
		t.Helper()
		arb := sup.sessionTurnArbiter(sid, vendor)
		arb.mu.Lock()
		defer arb.mu.Unlock()
		if arb.openGen != "" {
			t.Fatalf("turn %s is still open", arb.openGen)
		}
	}
	for _, fixture := range []struct {
		name, donePrompt, startPrompt string
		startAfterStopMs              int64
		blocked, opensNext            bool
	}{
		// The same prompt is the same turn, whatever its clock says.
		{name: "late_start_same_prompt", donePrompt: "p-done", startPrompt: "p-done", startAfterStopMs: 1},
		// A Stop without a prompt identity is matched by time, the boundary included.
		{name: "late_start_without_prompt", startPrompt: "p-done"},
		{name: "next_prompt_in_window", donePrompt: "p-done", startPrompt: "p-next", startAfterStopMs: -1, opensNext: true},
		{name: "later_start_without_prompt", startPrompt: "p-next", startAfterStopMs: 1, opensNext: true},
		{name: "evidence_after_wait_wins", donePrompt: "p-done", startPrompt: "p-done", startAfterStopMs: 2, blocked: true},
	} {
		t.Run(fixture.name, func(t *testing.T) {
			r := newRig(t)
			at := time.Now().Add(time.Second).UnixMilli()
			r.stop("first", fixture.donePrompt, at)
			r.reserved()
			if fixture.blocked {
				r.sup.setTUIBlocked(sid, vendor, true, "Bash", "vendor-hook", "", at+1)
				r.settle()
			}
			r.sup.openNativeTurn(sid, fixture.startPrompt, at+fixture.startAfterStopMs, "transcript")
			r.settle()
			switch {
			case fixture.opensNext:
				r.stop("second", fixture.startPrompt, at+10)
				r.settle()
				r.expect(started(2), started(1), done(1), done(2))
			case fixture.blocked:
				r.expect(started(2)) // opened by the evidence itself, before any further Stop
				r.stop("second", fixture.startPrompt, at+10)
				r.settle()
				r.expect(started(2), done(2))
			default:
				r.expect(started(1), done(1))
			}
			assertNoOpenTurn(t, r.sup)
		})
	}
	// A web message reaches the daemon around a terminal turn. Every sentence gets answered; every turn must
	// end, nothing may stay open, and the link may only ever name a turn the arbiter accepted.
	for _, crossing := range []string{"fast_answer", "registered_while_start_reported", "slow_answer", "completion_pending",
		"stale_run", "ended_turn_joined", "reopened", "upgrade_hold"} {
		t.Run("web_message_crosses_terminal_turn/"+crossing, func(t *testing.T) {
			r := newRig(t)
			const relayG = "relay-g"
			startedG, doneG := string(wire.TypeTurnStarted)+" "+relayG, string(wire.TypeTurnDone)+" "+relayG
			at := time.Now().Add(time.Second).UnixMilli()
			arb := r.sup.sessionTurnArbiter(sid, vendor)
			web := func() { r.link.noteTurnStarted(wire.TurnStarted{SessionID: sid, Generation: relayG}) }
			linked := func(want string) {
				t.Helper()
				if got := r.link.peekTUITurnGeneration(sid); got != want {
					t.Fatalf("current turn is %q, want %q", got, want)
				}
			}
			// The completion has taken its generation and is waiting out arbitration.
			pending := func(n uint64) {
				t.Helper()
				g, _ := wire.DaemonGeneration(sid, n)
				for end := time.Now().Add(3 * time.Second); ; time.Sleep(time.Millisecond) {
					arb.mu.Lock()
					_, ok := arb.closing[g]
					arb.mu.Unlock()
					if ok {
						return
					}
					if time.Now().After(end) {
						t.Fatalf("no completion pending for %s", g)
					}
				}
			}
			reopen := func(next string) {
				t.Helper()
				if err := r.sup.bindArbiterRun(sid, vendor, next, ""); err != nil {
					t.Fatal(err)
				}
			}
			switch crossing {
			case "fast_answer": // answered before its start was reported: a new conversation's first sentence, or a terminal one
				r.stop("first", "p-first", at)
				r.reserved()
				web()
				r.settle()
				r.expect(started(1), done(1))
				r.stop("second", "p-web", at+10)
				r.settle()
				r.expect(started(1), done(1), startedG, doneG)
			case "registered_while_start_reported":
				emit, registered, caught := r.sup.emitCritical, make(chan struct{}), false
				var once sync.Once
				r.sup.SetCriticalEmitter(func(f wire.Frame) bool {
					if f.Type == wire.TypeTurnStarted {
						once.Do(func() {
							// The arbiter is locked while it publishes: wait until registration is queued on it.
							go func() {
								defer close(registered) // the run is named, so the first wait on the arbiter is register itself
								r.link.noteTurnStarted(wire.TurnStarted{SessionID: sid, RunID: run, Generation: relayG})
							}()
							buf := make([]byte, 1<<20)
							for end := time.Now().Add(3 * time.Second); !caught && time.Now().Before(end); time.Sleep(time.Millisecond) {
								for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
									caught = caught || strings.Contains(g, "(*turnArbiter).register(") && strings.Contains(g, "Mutex")
								}
							}
						})
					}
					return emit(f)
				})
				r.stop("first", "p-first", at)
				r.settle()
				<-registered
				if !caught {
					t.Fatal("registration did not arrive while the start was being published")
				}
				r.expect(started(1), done(1))
				r.stop("second", "p-web", at+10)
				r.settle()
				r.expect(started(1), done(1), startedG, doneG)
			case "slow_answer": // still being answered when the web message arrives
				r.sup.openNativeTurn(sid, "p-first", at, "transcript")
				web()
				r.stop("first", "p-first", at+5)
				r.settle()
				r.sup.openNativeTurn(sid, "p-web", at+10, "transcript")
				r.stop("second", "p-web", at+20)
				r.settle()
				r.expect(started(1), startedG, doneG, started(2), done(2))
			case "completion_pending": // answered, its report still pending when the web message arrives
				r.sup.openNativeTurn(sid, "p-first", at, "transcript")
				r.stop("first", "p-first", at+5)
				pending(1)
				web()
				r.settle()
				r.expect(started(1), done(1))
				r.stop("second", "p-web", at+10)
				r.settle()
				r.expect(started(1), done(1), startedG, doneG)
			case "stale_run": // registration for a replaced run, after the new run opened its own turn
				reopen(run + "-reopened")
				r.sup.openNativeTurn(sid, "p-next", at, "transcript")
				r.link.noteTurnStarted(wire.TurnStarted{SessionID: sid, RunID: run, Generation: relayG})
				r.stop("next", "p-next", at+10)
				r.settle()
				r.expect(started(1), done(1))
			case "ended_turn_joined": // "send now" borrows a turn that has just ended
				web()
				r.stop("first", "p-first", at)
				r.settle()
				web()
				linked("")
				r.sup.openNativeTurn(sid, "p-join", at+10, "transcript")
				r.stop("joined", "p-join", at+20)
				r.settle()
				r.expect(startedG, doneG, started(1), done(1))
			case "reopened": // neither the old turn nor a pending old completion survives into the new run
				web()
				reopen(run + "-reopened")
				linked("")
				r.stop("next", "p-next", at)
				r.settle()
				r.expect(started(1), done(1))
				r.stop("late", "p-late", at+10)
				pending(2)
				reopen(run + "-again")
				r.settle() // refused for good, so it is dropped instead of retried
				r.expect(started(1), done(1))
			default: // a message already being written as an upgrade drain takes hold
				release, idle := arb.holdIdle(run)
				if !idle {
					t.Fatal("not idle")
				}
				web()
				linked(relayG)
				if arb.stillIdle(run) {
					t.Fatal("the drain does not see the registered turn")
				}
				r.link.noteTurnStarted(wire.TurnStarted{SessionID: sid, RunID: "run-other", Generation: "relay-other"})
				linked(relayG)
				release()
				r.stop("first", "p-first", at)
				r.settle()
				r.expect(startedG, doneG)
			}
			assertNoOpenTurn(t, r.sup)
			linked("")
		})
	}
	// With the Stop hook active, the turn's own "working" report can still be in the output buffer
	// and be handled after the Stop.
	t.Run("late_program_status", func(t *testing.T) {
		r := newRig(t)
		r.ps.observeProgramStatus(programStatusReport{state: "idle"})
		r.stop("first", "p-done", time.Now().UnixMilli())
		r.reserved()
		time.Sleep(5 * time.Millisecond)
		r.ps.observeProgramStatus(programStatusReport{state: "working"})
		r.ps.observeProgramStatus(programStatusReport{state: "idle"})
		r.settle()
		r.expect(started(1), done(1))
		assertNoOpenTurn(t, r.sup)
	})
	// The interrupt marker and the next prompt are read together: the next prompt is later than the
	// interruption even though both are processed after it was recorded.
	t.Run("next_prompt_after_interrupt", func(t *testing.T) {
		r := newRig(t)
		marked := time.Now().UnixMilli() + 1
		time.Sleep(20 * time.Millisecond)
		var off int64
		feed := func(kind, uuid, prompt, text string, at int64) {
			line := fmt.Sprintf(`{"type":%q,"uuid":%q,"promptId":%q,"timestamp":%q,"version":"2.1.320","message":{"role":%q,"content":[{"type":"text","text":%q}]}}`,
				kind, uuid, prompt, time.UnixMilli(at).UTC().Format(time.RFC3339Nano), kind, text)
			end := off + int64(len(line)) + 1
			r.ps.queueConvLine(nativeLine{Data: []byte(line), Start: off, End: end})
			off = end
			r.ps.flushConvLines(true)
		}
		// This turn was already running when the arbiter was created, so the arbiter never opened it.
		feed("user", "u-1", "p-cut", "first request", r.loadedAt)
		feed("user", "u-2", "p-cut", "[Request interrupted by user]", marked)
		r.reserved()
		feed("user", "u-3", "p-next", "next request", marked+1)
		r.settle()
		r.expect(started(2), started(1), done(1))
		r.stop("second", "p-next", time.Now().UnixMilli())
		r.settle()
		r.expect(started(2), started(1), done(1), done(2))
		assertNoOpenTurn(t, r.sup)
	})
}

// KD-1: a native Stop after a self-dismissed permission prompt closes the turn.
func TestClaudeStopAfterSelfDismissedPermissionEndsTurn(t *testing.T) {
	const sid, vendor = "s-self-dismissed", "claude-code"
	newRig := func(t *testing.T) (*ProcSupervisor, *ptySession, <-chan wire.Frame) {
		t.Helper()
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
		frames := make(chan wire.Frame, 16)
		emit := func(f wire.Frame) {
			if f.Type == wire.TypeSessionBlocked || f.Type == wire.TypeTurnDone {
				frames <- f
			}
		}
		sup := NewProcSupervisor(t.Context(), &Config{}, emit, nil, zap.NewNop())
		sup.SetCriticalEmitter(func(f wire.Frame) bool { emit(f); return true })
		ps := &ptySession{sessionID: sid, sup: sup}
		ps.configureConv(vendor)
		sup.sessions[sid], sup.sessMeta[sid] = ps, sessionMeta{vendor: vendor}
		if err := sup.bindArbiterRun(sid, vendor, "run-self-dismissed", ""); err != nil {
			t.Fatal(err)
		}
		return sup, ps, frames
	}
	permission := tallPanelBytes(t, "claude-hook-permissionrequest-bash.json")
	notification := tallPanelBytes(t, "claude-hook-notification-permission-prompt.json")
	sendBlocked := func(t *testing.T, sup *ProcSupervisor, payload []byte, at int64) {
		t.Helper()
		record, ok := normalizeVendorWaitOutcome(vendor, "blocked", payload)
		record.ObservedAtMs = at
		if !ok || !sup.reportTUIOutcome(sid, vendor, record) {
			t.Fatal("permission hook rejected")
		}
	}
	stop := func(t *testing.T, sup *ProcSupervisor, message string, at int64) {
		t.Helper()
		payload := []byte(fmt.Sprintf(`{"hook_event_name":"Stop","session_id":"native-self-dismissed","last_assistant_message":%q}`, message))
		record, ok := normalizeVendorOutcome(vendor, "completed", payload)
		record.ObservedAtMs = at
		if !ok || !sup.reportTUIOutcome(sid, vendor, record) {
			t.Fatal("Stop hook rejected")
		}
	}
	wait := func(t *testing.T, frames <-chan wire.Frame, want wire.Type) wire.Frame {
		t.Helper()
		select {
		case f := <-frames:
			if f.Type != want {
				t.Fatalf("received %s before %s: %s", f.Type, want, f.Payload)
			}
			return f
		case <-time.After(5 * time.Second):
			t.Fatalf("no %s emitted", want)
			return wire.Frame{}
		}
	}
	assertBlocked := func(t *testing.T, frames <-chan wire.Frame, blocked bool, tool, source string) {
		t.Helper()
		f := wait(t, frames, wire.TypeSessionBlocked)
		var got wire.SessionBlocked
		if err := f.Decode(&got); err != nil || got.SessionID != sid || got.Blocked != blocked || got.Tool != tool || got.Source != source {
			t.Fatalf("unexpected waiting transition: %s (%v)", f.Payload, err)
		}
	}
	assertDone := func(t *testing.T, frames <-chan wire.Frame, message string) string {
		t.Helper()
		f := wait(t, frames, wire.TypeTurnDone)
		var got wire.TurnDone
		if err := f.Decode(&got); err != nil || got.SessionID != sid || got.Code != "completed" || got.Message != message || got.Generation == "" {
			t.Fatalf("unexpected turn.done: %s (%v)", f.Payload, err)
		}
		return got.Generation
	}

	sup, ps, frames := newRig(t)
	at := time.Now().UnixMilli()
	sendBlocked(t, sup, permission, at)
	assertBlocked(t, frames, true, "Bash", "vendor-hook")
	sendBlocked(t, sup, notification, at+1)
	assertBlocked(t, frames, true, "", "vendor-hook")
	if ps.convSignal.Load() == nil {
		t.Fatal("permission hook did not reach the conversation projection")
	}
	stop(t, sup, "Permission closed", at+2)
	assertBlocked(t, frames, false, "", "turn-ended")
	if ps.convSignal.Load() != nil {
		t.Fatal("permission proof remained after Stop")
	}
	first := assertDone(t, frames, "Permission closed")
	stop(t, sup, "Next turn completed", at+3)
	if next := assertDone(t, frames, "Next turn completed"); next == first {
		t.Fatalf("a distinct Stop reused generation %q", next)
	}

	// The same prompt inside a turn the relay opened: its completion must name that turn, or the relay keeps the
	// conversation busy and everything queued behind it waits forever.
	t.Run("relay turn keeps its generation", func(t *testing.T) {
		sup, _, frames := newRig(t)
		link := &RelayLink{sup: sup, log: zap.NewNop(), send: make(chan linkItem, 16)}
		sup.SetTurnGenerationCapture(link.peekTUITurnGeneration)
		sup.SetCriticalEmitter(link.emitCritical)
		link.noteTurnStarted(wire.TurnStarted{SessionID: sid, RunID: "run-self-dismissed", Generation: "relay-g"})
		sendBlocked(t, sup, permission, at)
		assertBlocked(t, frames, true, "Bash", "vendor-hook")
		stop(t, sup, "Permission closed", at+1)
		assertBlocked(t, frames, false, "", "turn-ended")
		if !sup.awaitPendingTUIOutcomes(sid) {
			t.Fatal("Stop arbitration did not settle")
		}
		ended := 0
		for len(link.send) > 0 {
			// The daemon confirms the start of a relay turn right before ending it; both must name that turn.
			frame := (<-link.send).Frame
			var turn wire.TurnDone
			if frame.Decode(&turn) != nil || turn.Generation != "relay-g" {
				t.Fatalf("every turn frame must keep the relay generation, got %s: %s", frame.Type, frame.Payload)
			}
			if frame.Type == wire.TypeTurnDone {
				ended++
			}
		}
		if ended != 1 {
			t.Fatalf("one Stop must end exactly one turn, got %d", ended)
		}
	})

	t.Run("wait registered after Stop wins arbitration", func(t *testing.T) {
		sup, _, frames := newRig(t)
		stop(t, sup, "Stop observed first", at)
		sendBlocked(t, sup, permission, at+1)
		assertBlocked(t, frames, true, "Bash", "vendor-hook")
		if !sup.awaitPendingTUIOutcomes(sid) {
			t.Fatal("Stop arbitration did not settle")
		}
		select {
		case frame := <-frames:
			t.Fatalf("wait must suppress Stop, got %s: %s", frame.Type, frame.Payload)
		default:
		}
	})
}

// 防：用户在终端里按 Esc 打断 Claude Code，它不触发 Stop 钩子，relay 一直以为这一轮还在跑，
// 之后终端回车提示「暂时无法安全提交本轮」、网页发送一直停在「正在送达」（2026-11-04 生产实撞）。
// 记录里那条「[Request interrupted by user]」就是这一轮结束的原生证据：要收束成 cancelled 的 turn.done，
// 且不带摘要（用户自己打断的，不发「完成」提醒）。
func TestClaudeEscInterruptEndsTurn(t *testing.T) {
	for _, screenFirst := range []bool{false, true} {
		name, key := "marker", "u-2"
		if screenFirst {
			name, key = "late-marker", "u-1"
		}
		t.Run(name, func(t *testing.T) {
			t.Setenv("KITE_DAEMON_CONF_FILE", t.TempDir()+"/daemon.json")
			var dones []wire.Frame
			sup := NewProcSupervisor(context.Background(), &Config{}, func(f wire.Frame) {
				if f.Type == wire.TypeTurnDone {
					dones = append(dones, f)
				}
			}, nil, zap.NewNop())
			sup.SetTurnGenerationCapture(func(string) string { return "g-running" })
			const sid = "s-claude-esc"
			sess := &ptySession{sessionID: sid, sup: sup, tty: ttySpecFor("claude-code"), be: &promptWriteRecorder{}}
			sess.configureConv("claude-code")
			sup.mu.Lock()
			sup.sessions[sid] = sess
			sup.sessMeta[sid] = sessionMeta{vendor: "claude-code"}
			sup.mu.Unlock()

			at := time.Now().Add(2 * time.Second)
			ts := func(d time.Duration) string { return at.Add(d).UTC().Format(time.RFC3339Nano) }
			lines := []string{
				fmt.Sprintf(`{"type":"user","uuid":"u-1","parentUuid":null,"timestamp":%q,"version":"2.1.320","message":{"role":"user","content":[{"type":"text","text":"把这个函数重构一下"}]}}`, ts(0)),
				fmt.Sprintf(`{"type":"assistant","uuid":"a-1","parentUuid":"u-1","timestamp":%q,"version":"2.1.320","message":{"model":"claude-opus-5-5","content":[{"type":"text","text":"好的，我先读一下这个文件。"}]}}`, ts(time.Second)),
				fmt.Sprintf(`{"type":"user","uuid":"u-2","parentUuid":"a-1","timestamp":%q,"version":"2.1.320","message":{"role":"user","content":[{"type":"text","text":"[Request interrupted by user]"}]}}`, ts(2*time.Second)),
			}
			var off int64
			for i, line := range lines {
				if i == 2 && screenFirst {
					sess.flushConvLines(true)
					if err := sup.Stop(wire.SessionStop{SessionID: sid}); err != nil {
						t.Fatal(err)
					}
					turn, _ := sess.convProj.CurrentTurn()
					if !sess.convProj.InterruptAtPrompt(turn, at.Add(1500*time.Millisecond).UnixMilli()) {
						t.Fatal("原生标记前应已收束这一轮")
					}
				}
				end := off + int64(len(line)) + 1
				sess.queueConvLine(nativeLine{Data: []byte(line), Start: off, End: end})
				off = end
			}
			sess.flushConvLines(true)
			if !sup.awaitPendingTUIOutcomes(sid) {
				t.Fatal("轮末上报未完成")
			}
			if len(dones) != 1 {
				t.Fatalf("一次打断只应收束一轮，得到 %d", len(dones))
			}
			var done wire.TurnDone
			if err := dones[0].Decode(&done); err != nil || done.SessionID != sid || done.Generation != "g-running" || done.Code != "cancelled" || done.Message != "" {
				t.Fatalf("打断应收束为无摘要的 cancelled：%+v err=%v", done, err)
			}
			if sup.reportTUITurnDone(sid, "claude-code", tuiCompletionRecord{Outcome: "completed", EventID: "claude-interrupt:" + key, StableID: true, Code: "cancelled"}) {
				t.Fatal("同一次打断重复上报必须去重")
			}
		})
	}
}
