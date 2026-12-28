package daemon

import (
	"bufio"
	"encoding/json"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/acp"
	"github.com/lumenlanai/kite/internal/daemon/adapter"
	"github.com/lumenlanai/kite/wire"
)

type sendNowRig struct {
	t      *testing.T
	s      *acpSession
	link   *RelayLink
	out    *dshOut
	native net.Conn
	frames chan acp.Request
}

type sendNowPeerConn struct {
	net.Conn
	afterPermission func()
}

func (c *sendNowPeerConn) Write(data []byte) (int, error) {
	n, err := c.Conn.Write(data)
	var response acp.Response
	if err == nil && c.afterPermission != nil && json.Unmarshal(data, &response) == nil && string(response.ID) == "700" {
		c.afterPermission()
	}
	return n, err
}

func newSendNowRig(t *testing.T, vendor, version string, hooks dshHooks, afterPermission ...func()) *sendNowRig {
	t.Helper()
	return newACPRig(t, vendor, version, nil, hooks, afterPermission...)
}

// newSteerRig is a DeepSeek peer that declares the steer capability at initialize.
func newSteerRig(t *testing.T) *sendNowRig {
	t.Helper()
	return newACPRig(t, "deepseek-harness", "0.0.1", map[string]any{"_meta": map[string]any{"kite.steer": 1}}, dshHooks{})
}

func newACPRig(t *testing.T, vendor, version string, capabilities map[string]any, hooks dshHooks, afterPermission ...func()) *sendNowRig {
	t.Helper()
	row, _ := rowFor(vendor)
	root, log, out := t.TempDir(), zap.NewNop(), &dshOut{}
	client, native := net.Pipe()
	s := newACPSession(dshOptions{Vendor: vendor, Profile: row.acp, SessionID: "send-now", Workspace: root,
		Log: log, Emit: out.emit, LedgerDir: filepath.Join(root, "ledger"), RecordsDir: filepath.Join(root, "records"), Hooks: hooks})
	var writer net.Conn = client
	if len(afterPermission) != 0 {
		writer = &sendNowPeerConn{Conn: client, afterPermission: afterPermission[0]}
	}
	s.peer = acp.NewPeer(writer, client, s.handleRequest, s.handleNotification)
	s.peer.AfterRespond = s.afterACPResponse
	t.Cleanup(func() {
		_ = s.ForceKill()
		_ = native.Close()
		_ = client.Close()
	})
	sup := &ProcSupervisor{sessions: map[string]adapter.Session{s.id: s}, log: log, emit: out.emit}
	r := &sendNowRig{t: t, s: s, link: &RelayLink{sup: sup, log: log}, out: out, native: native, frames: make(chan acp.Request, 32)}
	go func() { _ = s.peer.Serve(t.Context()) }()
	go func() {
		defer close(r.frames)
		scan := bufio.NewScanner(native)
		enc := json.NewEncoder(native)
		for scan.Scan() {
			var frame acp.Request
			if json.Unmarshal(scan.Bytes(), &frame) != nil {
				t.Error("invalid ACP frame")
				return
			}
			switch frame.Method {
			case "initialize":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]any{
					"protocolVersion": 1, "agentInfo": map[string]string{"version": version}, "agentCapabilities": capabilities}})
			case "session/new":
				_ = enc.Encode(map[string]any{"jsonrpc": "2.0", "id": frame.ID, "result": map[string]string{"sessionId": "native-send-now"}})
			default:
				r.frames <- frame
			}
		}
	}()
	if err := s.handshake(t.Context(), ""); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *sendNowRig) dispatch(kind wire.Type, data any) {
	r.t.Helper()
	f, err := wire.NewFrame(kind, data)
	if err != nil {
		r.t.Fatal(err)
	}
	r.link.dispatch(f)
}

func (r *sendNowRig) send(id, gen, busy string, join bool) {
	r.dispatch(wire.TypeTermDeliver, wire.TermDeliver{SessionID: r.s.id, DeliveryID: id, Generation: gen, Join: join,
		WhenBusy: busy, Text: "请处理消息 " + id, Source: "mcp", QueuePolicy: "wait"})
}

func (r *sendNowRig) fromAgent(frame map[string]any) {
	r.t.Helper()
	frame["jsonrpc"] = "2.0"
	if err := r.native.SetWriteDeadline(time.Now().Add(3 * time.Second)); err != nil {
		r.t.Fatal(err)
	}
	if err := json.NewEncoder(r.native).Encode(frame); err != nil {
		r.t.Fatal(err)
	}
}

func (r *sendNowRig) next(method string) acp.Request {
	r.t.Helper()
	select {
	case frame, ok := <-r.frames:
		if !ok || frame.Method != method {
			r.t.Fatalf("ACP frame %q, want %q", frame.Method, method)
		}
		return frame
	case <-time.After(3 * time.Second):
		r.t.Fatalf("no ACP frame %q", method)
		return acp.Request{}
	}
}

func (r *sendNowRig) prompt(id string) acp.Request {
	r.t.Helper()
	f := r.next("session/prompt")
	var params struct{ Prompt []struct{ Text string } }
	if json.Unmarshal(f.Params, &params) != nil || len(params.Prompt) == 0 || params.Prompt[0].Text != "请处理消息 "+id {
		r.t.Fatalf("prompt for %s: %s", id, f.Params)
	}
	return f
}

func (r *sendNowRig) finish(f acp.Request, reason string) {
	r.fromAgent(map[string]any{"id": f.ID, "result": map[string]any{"stopReason": reason, "usage": map[string]int{"inputTokens": 2}}})
}

func (r *sendNowRig) answer(f acp.Request, outcome string) {
	r.fromAgent(map[string]any{"id": f.ID, "result": map[string]string{"outcome": outcome}})
}

func (r *sendNowRig) fail(f acp.Request, code int, message string) {
	r.fromAgent(map[string]any{"id": f.ID, "error": map[string]any{"code": code, "message": message}})
}

func (r *sendNowRig) receipt(id, outcome string) {
	r.t.Helper()
	eventually(r.t, id+" "+outcome, func() bool { return r.out.last(id) == outcome })
}

func (r *sendNowRig) receipts(id string) []wire.TermDelivered {
	var rows []wire.TermDelivered
	for _, f := range r.out.ofType(wire.TypeTermDelivered) {
		var row wire.TermDelivered
		if f.Decode(&row) == nil && row.DeliveryID == id {
			rows = append(rows, row)
		}
	}
	return rows
}

func (r *sendNowRig) open() acp.Request {
	r.send("A", "", "queue", false)
	r.receipt("A", "ready")
	r.send("A", "G1", "queue", false)
	a := r.prompt("A")
	r.receipt("A", "written")
	return a
}
func (r *sendNowRig) quiet() {
	r.t.Helper()
	select {
	case frame := <-r.frames:
		r.t.Fatalf("unexpected ACP %s: %s", frame.Method, frame.Params)
	case <-time.After(25 * time.Millisecond):
	}
}
func (r *sendNowRig) permission() {
	r.fromAgent(map[string]any{"id": 700, "method": "session/request_permission", "params": map[string]any{
		"sessionId": "native-send-now", "toolCall": map[string]string{"toolCallId": "tool-1", "kind": "execute", "title": "Run tool"},
		"options": []map[string]string{{"optionId": "once", "kind": "allow_once", "name": "Allow once"}},
	}})
	eventually(r.t, "permission request", func() bool { return len(r.out.ofType(wire.TypePermissionReq)) == 1 })
}
func (r *sendNowRig) users() []string {
	var users []string
	for _, item := range r.s.snapshotDSH(wire.ConvSnapshotRequest{}).Items {
		if item.Kind == "user" {
			users = append(users, item.Text)
		}
	}
	return users
}

func TestACPJoinRunningTurn(t *testing.T) {
	for _, name := range []string{"one", "two", "first_write_delayed", "natural_during_write", "already_closed"} {
		t.Run(name, func(t *testing.T) {
			var hooks dshHooks
			started, release := make(chan struct{}), make(chan struct{})
			if name == "natural_during_write" || name == "first_write_delayed" {
				hooks.beforePromptRead = func(id string) {
					if (id == "A" && name == "first_write_delayed") || (id == "B" && name == "natural_during_write") {
						close(started)
						select {
						case <-release:
						case <-t.Context().Done():
						}
					}
				}
			}
			r := newSendNowRig(t, "antigravity", "1.5.27", hooks)
			if name == "first_write_delayed" {
				r.send("A", "G1", "queue", false)
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("A did not reach write lane")
				}
				r.send("B", "G1", "interject", true)
				admitted := make(chan struct{})
				r.link.sup.promptOrder.submit(r.s.id, true, func() { close(admitted) })
				select {
				case <-admitted:
				case <-time.After(3 * time.Second):
					t.Fatal("B was not admitted")
				}
				r.quiet()
				close(release)
				a, b := r.prompt("A"), r.prompt("B")
				r.finish(a, "end_turn")
				r.finish(b, "end_turn")
				r.receipt("B", "delivered")
				return
			}
			a := r.open()
			if name == "already_closed" {
				r.finish(a, "end_turn")
				eventually(t, "closed turn", func() bool { return len(r.out.turnStates()) == 2 })
				r.send("B", "G1", "interject", true)
				r.receipt("B", "waiting/waiting_turn")
				if got := r.receipts("B"); len(got) != 1 || got[0].Generation != "" {
					t.Fatalf("late join: %+v", got)
				}
				r.quiet()
				return
			}
			r.send("B", "G1", "interject", true)
			if name == "natural_during_write" {
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("B did not reach write lane")
				}
				r.finish(a, "end_turn")
				r.receipt("A", "delivered")
				close(release)
			}
			b := r.prompt("B")
			if name == "two" {
				r.send("C", "G1", "interject", true)
				r.receipt("C", "waiting/waiting_answer")
				r.quiet()
			}
			if name != "natural_during_write" {
				r.finish(a, "end_turn")
				r.receipt("A", "delivered")
			}
			if states := r.out.turnStates(); len(states) != 1 {
				t.Fatalf("premature turn close %v", states)
			}
			want := []string{"请处理消息 A", "请处理消息 B"}
			if name == "two" {
				c := r.prompt("C")
				r.finish(b, "end_turn")
				r.finish(c, "end_turn")
				r.receipt("C", "delivered")
				want = append(want, "请处理消息 C")
			} else {
				r.finish(b, "end_turn")
			}
			r.receipt("B", "delivered")
			eventually(t, "single turn close", func() bool { return slices.Equal(r.out.turnStates(), []string{"running", "done"}) })
			if got := r.users(); !slices.Equal(got, want) {
				t.Fatalf("projected users %v, want %v", got, want)
			}
			if got := r.out.delivered("B"); !slices.Equal(got, []string{"written", "delivered"}) {
				t.Fatalf("B receipts %v", got)
			}
		})
	}
	t.Run("confirmation keeps queued notice", func(t *testing.T) {
		r := newSendNowRig(t, "antigravity", "1.5.27", dshHooks{})
		a := r.open()
		const nid = "notice:host:1"
		reminder := wire.TermDeliver{SessionID: r.s.id, DeliveryID: nid, Text: "请处理消息 " + nid, Generation: "G1", Source: memberNoticeSource, QueuePolicy: "wait"}
		r.dispatch(wire.TypeTermDeliver, reminder)
		r.receipt(nid, "waiting/waiting_turn")
		zero := int64(0)
		confirm := wire.TermDeliver{SessionID: r.s.id, DeliveryID: nid, Text: reminder.Text, Generation: "", Source: memberNoticeSource, DeadlineInMs: &zero}
		r.dispatch(wire.TypeTermDeliver, confirm)
		eventually(t, "confirmation did not kill queued reminder", func() bool {
			for _, row := range r.receipts(nid) {
				if row.Outcome == wire.DeliverFailed && row.Reason == wire.DeliverReasonTimeout {
					return false
				}
			}
			r.s.mu.Lock()
			_, entry := r.s.led.entry(nid)
			queued := len(r.s.fifo) == 1
			r.s.mu.Unlock()
			return entry != nil && queued
		})
		r.finish(a, "end_turn")
		r.receipt("A", "delivered")
		b := r.prompt(nid)
		r.finish(b, "end_turn")
		r.receipt(nid, "delivered")
	})
}

func TestACPJoinGate(t *testing.T) {
	for _, tc := range []struct {
		name, version, generation, busy string
		allowed                         bool
	}{
		{"old", "1.5.26", "G1", "interject", false},
		{"minimum", "1.5.27", "G1", "interject", true},
		{"prefix", "v1.5.27", "G1", "interject", true},
		{"banner", "agy 1.5.27", "G1", "interject", true},
		{"unknown", "unknown", "G1", "interject", false},
		{"wrong_generation", "1.5.27", "other", "interject", false},
		{"configuring", "1.5.27", "G1", "interject", false},
		{"upgrade", "1.5.27", "G1", "interject", false},
		{"queue", "1.5.27", "G1", "queue", false},
		{"existing_fifo", "1.5.27", "G1", "interject", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSendNowRig(t, "antigravity", tc.version, dshHooks{})
			a := r.open()
			r.s.mu.Lock()
			r.s.configuring = tc.name == "configuring"
			r.s.upgradeHold = tc.name == "upgrade"
			r.s.mu.Unlock()
			if tc.name == "existing_fifo" {
				r.send("B", "", "queue", false)
				r.receipt("B", "waiting/waiting_turn")
			} else if tc.allowed {
				r.send("B", "", "interject", false)
				r.receipt("B", "ready")
			}
			r.send("B", tc.generation, tc.busy, true)
			if tc.allowed {
				b := r.prompt("B")
				r.finish(a, "end_turn")
				r.finish(b, "end_turn")
				r.receipt("B", "delivered")
			} else {
				want := 1
				if tc.name == "existing_fifo" {
					want = 2
				}
				eventually(t, "exact waiting receipts", func() bool { return len(r.receipts("B")) == want })
				r.quiet()
				got := r.receipts("B")
				if last := got[len(got)-1]; last.Generation != "" || last.Outcome != "waiting" || last.Reason != "waiting_turn" {
					t.Fatalf("gate receipt %+v", last)
				}
			}
		})
	}
}

func TestACPJoinPermission(t *testing.T) {
	for _, name := range []string{"answer_first", "turn_first", "nonblocking", "during_configuration"} {
		t.Run(name, func(t *testing.T) {
			releaseResponse := make(chan struct{})
			startedPrompt := make(chan struct{})
			var hooks dshHooks
			var beforeResponseReturn []func()
			if name == "answer_first" {
				hooks.beforePromptRead = func(id string) {
					if id == "B" {
						close(startedPrompt)
					}
				}
				beforeResponseReturn = append(beforeResponseReturn, func() {
					select {
					case <-releaseResponse:
					case <-t.Context().Done():
					}
				})
			}
			r := newSendNowRig(t, "antigravity", "1.5.27", hooks, beforeResponseReturn...)
			a := r.open()
			if name == "nonblocking" {
				if err := r.s.OpenAsk("ask-1", "tool-1", "选择输出方式", []dshAskOption{{ID: "plain", Label: "纯文本"}}, false); err != nil {
					t.Fatal(err)
				}
				r.send("B", "G1", "interject", true)
				b := r.prompt("B")
				r.finish(a, "end_turn")
				r.finish(b, "end_turn")
				r.receipt("B", "delivered")
				return
			}
			r.permission()
			r.send("B", "G1", "interject", true)
			r.receipt("B", "waiting/waiting_answer")
			r.quiet()
			if name == "turn_first" {
				r.send("ordinary", "", "queue", false)
				r.receipt("ordinary", "waiting/waiting_turn")
				r.finish(a, "end_turn")
				for {
					select {
					case f := <-r.frames:
						if f.Method == "session/prompt" {
							var params struct{ Prompt []struct{ Text string } }
							if json.Unmarshal(f.Params, &params) != nil || len(params.Prompt) == 0 || params.Prompt[0].Text != "请处理消息 B" {
								t.Fatalf("held prompt lost priority: %s", f.Params)
							}
							r.finish(f, "end_turn")
							r.receipt("B", "delivered")
							return
						}
					case <-time.After(3 * time.Second):
						t.Fatal("no prompt after natural finish")
					}
				}
			}
			if name == "during_configuration" {
				r.s.mu.Lock()
				r.s.configuring = true
				r.s.mu.Unlock()
			}
			if err := r.s.AnswerWait("acp:tool-1", []string{"once"}); err != nil {
				t.Fatal(err)
			}
			if f := r.next(""); string(f.ID) != "700" {
				t.Fatalf("permission reply not first: %+v", f)
			}
			if name == "answer_first" {
				select {
				case <-startedPrompt:
					t.Fatal("began writing before the permission response write returned")
				case <-time.After(25 * time.Millisecond):
				}
				close(releaseResponse)
			}
			if name == "during_configuration" {
				r.quiet()
				r.s.finishConfig()
			}
			b := r.prompt("B")
			r.finish(a, "end_turn")
			r.finish(b, "end_turn")
			r.receipt("B", "delivered")
		})
	}
}

func TestACPJoinRejected(t *testing.T) {
	t.Run("yielded_ask_reply", func(t *testing.T) {
		r := newSendNowRig(t, "antigravity", "1.5.27", dshHooks{})
		a := r.open()
		const waitID = "ask-1"
		if err := r.s.OpenAsk(waitID, "tool-1", "选择输出方式", []dshAskOption{{ID: "plain", Label: "纯文本"}}, false); err != nil {
			t.Fatal(err)
		}
		id, err := wire.ReplyDeliveryID(waitID, 1)
		if err != nil {
			t.Fatal(err)
		}
		r.dispatch(wire.TypeTermDeliver, wire.TermDeliver{SessionID: r.s.id, DeliveryID: id, Generation: "G1", Join: true,
			WhenBusy: "interject", Source: wire.DeliverSourceAskReply, Text: "请处理消息 " + id})
		b := r.prompt(id)
		r.send("C", "G1", "interject", true)
		r.receipt("C", "waiting/waiting_answer")
		r.finish(a, "end_turn")
		c := r.prompt("C")
		r.finish(b, "end_turn")
		r.receipt(id, "delivered")
		eventually(t, "answered card", func() bool {
			for _, item := range r.s.snapshotDSH(wire.ConvSnapshotRequest{}).Items {
				if item.Kind == "waiting" && item.State == "answered" {
					return true
				}
			}
			return false
		})
		r.finish(c, "end_turn")
	})
	for _, tc := range []struct {
		name, message, want string
		code                int
	}{
		{"exact", "Can't add this prompt to session: waiting on permission", "failed/not_sent", -32603},
		{"read_order", "Can't add this prompt to session: waiting on permission", "failed/not_sent", -32603},
		{"changed", "Internal error", "failed/agent_error", -32603},
		{"invalid_params", "Invalid params: prompt in flight", "failed/agent_error", -32602},
		{"predecessor_error", "Internal error", "failed/agent_error", -32603},
		{"second_interjection", "Can't add this prompt to session: waiting on permission", "failed/not_sent", -32603},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newSendNowRig(t, "antigravity", "1.5.27", dshHooks{})
			a := r.open()
			r.send("B", "G1", "interject", true)
			b := r.prompt("B")
			if tc.name == "predecessor_error" {
				r.fail(a, tc.code, tc.message)
				r.receipt("A", tc.want)
				if got := r.users(); len(got) != 1 {
					t.Fatalf("A error confirmed B: %v", got)
				}
				r.finish(b, "end_turn")
				r.receipt("B", "delivered")
				return
			}
			rejected, id := b, "B"
			want := []string{"请处理消息 A"}
			if tc.name == "second_interjection" {
				r.send("C", "G1", "interject", true)
				r.receipt("C", "waiting/waiting_answer")
				r.finish(a, "end_turn")
				r.receipt("A", "delivered")
				rejected, id = r.prompt("C"), "C"
				r.permission()
				want = append(want, "请处理消息 B")
				a = b
			}
			if tc.name == "read_order" {
				r.receipt("B", "written")
				func() {
					r.s.mu.Lock()
					defer r.s.mu.Unlock()
					r.fail(rejected, tc.code, tc.message)
					r.finish(a, "end_turn")
				}()
				r.receipt(id, tc.want)
			} else {
				r.fail(rejected, tc.code, tc.message)
				r.receipt(id, tc.want)
				if len(r.out.turnStates()) != 1 {
					t.Fatalf("rejected join closed a pending turn: %v", r.out.turnStates())
				}
				r.finish(a, "end_turn")
			}
			if got := r.users(); !slices.Equal(got, want) {
				t.Fatalf("rejected prompt in projection: %v", got)
			}
			eventually(t, "turn closed", func() bool { return len(r.out.turnStates()) == 2 })
			_, history, _, _ := r.s.rec.replayHistory()
			for _, event := range history {
				if event.DeliveryID == id {
					t.Fatalf("rejected prompt reached history: %+v", event)
				}
			}
		})
	}
}

func TestACPHeldLedger(t *testing.T) {
	for _, name := range []string{"duplicate", "withdraw", "deadline", "kill", "restore", "capacity",
		"steered_duplicate", "steered_deadline", "steered_late_deadline", "steered_kill", "steered_restore", "steered_capacity"} {
		t.Run(name, func(t *testing.T) {
			name, steered := strings.CutPrefix(name, "steered_")
			var r *sendNowRig
			held := "waiting/waiting_answer"
			if steered {
				r, held = newSteerRig(t), "written/native_queued"
				r.open()
			} else {
				r = newSendNowRig(t, "antigravity", "1.5.27", dshHooks{})
				r.open()
				r.permission()
			}
			if name == "capacity" {
				r.s.mu.Lock()
				for i := len(r.s.led.Entries); i < deliveryLedgerMaxEntries-1; i++ {
					id := fmt.Sprintf("active-%d", i)
					cmd := wire.TermDeliver{SessionID: r.s.id, DeliveryID: id, Text: "尚未结案的消息 " + id, Source: "mcp", Generation: "G1"}
					r.s.led.Entries = append(r.s.led.Entries, newDeliveryEntry(cmd, deliveryHashOf(cmd), r.s.clock.Now()))
				}
				r.s.mu.Unlock()
			}
			cmd := wire.TermDeliver{SessionID: r.s.id, DeliveryID: "B", Text: "请处理消息 B", Generation: "G1", Join: true, WhenBusy: "interject", Source: "mcp"}
			if name == "deadline" || name == "late_deadline" {
				deadline := int64(1000)
				cmd.DeadlineInMs = &deadline
			}
			r.dispatch(wire.TypeTermDeliver, cmd)
			r.receipt("B", held)
			var steer acp.Request
			if steered {
				steer = r.next("_kite/steer")
			}
			switch name {
			case "capacity":
				r.send("C", "G1", "interject", true)
				r.receipt("C", "failed/ledger_full")
				r.quiet()
			case "duplicate":
				r.dispatch(wire.TypeTermDeliver, cmd)
				eventually(t, "one duplicate receipt", func() bool { return len(r.receipts("B")) == 2 })
				cmd.Text += " changed"
				r.dispatch(wire.TypeTermDeliver, cmd)
				r.receipt("B", "failed/"+wire.DeliverReasonInvalid)
				if got := r.receipts("B"); len(got) != 3 {
					t.Fatalf("duplicate receipts: %+v", got)
				}
				if steered {
					r.quiet()
				}
			case "withdraw":
				r.dispatch(wire.TypeTermDeliveryCancel, wire.TermDeliveryCancel{SessionID: r.s.id, DeliveryID: "B"})
				r.receipt("B", "failed/canceled")
			case "deadline":
				if steered {
					r.next("$/cancel_request")
					r.answer(steer, "not_read")
				}
				r.receipt("B", "failed/timeout")
			case "late_deadline":
				r.answer(steer, "not_read")
				r.receipt("B", "failed/timeout")
				r.quiet()
			case "kill":
				if err := r.s.ForceKill(); err != nil {
					t.Fatal(err)
				}
				if !steered {
					r.receipt("B", "failed/returned_to_staged")
					return
				}
				r.receipt("B", "not_confirmed/uncertain")
				if got := r.receipts("B"); len(got) != 2 || got[1].Generation != "G1" {
					t.Fatalf("closing while steering: %+v", got)
				}
			case "restore":
				restored := newACPSession(dshOptions{SessionID: r.s.id, LedgerDir: r.s.ledgerDir})
				receipts, _, err := restored.restore()
				if err != nil {
					t.Fatal(err)
				}
				want := "failed/returned_to_staged"
				if steered {
					want = "not_confirmed/uncertain"
				}
				found := slices.ContainsFunc(receipts, func(d wire.TermDelivered) bool {
					return d.DeliveryID == "B" && d.Outcome+"/"+d.Reason == want && d.Generation == "G1"
				})
				if !found || len(restored.fifo) != 0 {
					t.Fatalf("held restore: %+v", receipts)
				}
			}
		})
	}
}

func TestACPJoinStop(t *testing.T) {
	for _, name := range []string{"writing", "written", "held"} {
		t.Run(name, func(t *testing.T) {
			started, release := make(chan struct{}), make(chan struct{})
			var hooks dshHooks
			if name == "writing" {
				hooks.beforePromptRead = func(id string) {
					if id == "B" {
						close(started)
						select {
						case <-release:
						case <-t.Context().Done():
						}
					}
				}
			}
			r := newSendNowRig(t, "antigravity", "1.5.27", hooks)
			a := r.open()
			if name == "held" {
				r.permission()
			}
			r.send("B", "G1", "interject", true)
			var b acp.Request
			switch name {
			case "held":
				r.receipt("B", "waiting/waiting_answer")
			case "written":
				b = r.prompt("B")
				r.receipt("B", "written")
			case "writing":
				select {
				case <-started:
				case <-time.After(3 * time.Second):
					t.Fatal("B did not reach writer")
				}
			}
			r.dispatch(wire.TypeSessionStop, wire.SessionStop{SessionID: r.s.id})
			if name == "writing" {
				close(release)
				b = r.prompt("B")
			}
			if name == "held" {
				var cancel, permissionReply bool
				for range 2 {
					select {
					case frame := <-r.frames:
						cancel = cancel || frame.Method == "session/cancel"
						permissionReply = permissionReply || frame.Method == "" && string(frame.ID) == "700"
					case <-time.After(3 * time.Second):
						t.Fatal("missing cancel or permission response")
					}
				}
				if !cancel || !permissionReply {
					t.Fatal("missing cancel or permission response")
				}
			} else {
				r.next("session/cancel")
			}
			r.finish(a, "cancelled")
			if name == "held" {
				r.receipt("B", "failed/returned_to_staged")
			} else {
				r.finish(b, "cancelled")
				r.receipt("B", "delivered")
			}
			eventually(t, "interrupted once", func() bool { return slices.Equal(r.out.turnStates(), []string{"running", "interrupted"}) })
			r.quiet()
		})
	}
}
