//go:build !windows

package daemon

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/internal/convproj"
	"github.com/lumenlanai/kite/wire"
)

// 回放用的 codex app-server：在 unix 套接字上讲 codex 的 JSON-RPC（WebSocket 帧），应答与通知逐帧取自
// testdata/codex_appserver 里真实 codex 录下的帧库，用例只决定「什么时候推哪一帧」。daemon 侧走的是
// 生产代码的同一条路：connectCodexAppServer 握手、codexProtoSession.start 建线程、deliverOnce 送达。

type codexReplayCall struct {
	Method string
	Params map[string]any
}

type codexReplayReq struct {
	srv *codexReplayServer
	id  json.RawMessage
	codexReplayCall
}

type codexReplayServer struct {
	t      *testing.T
	frames map[string]json.RawMessage
	sock   string
	thread string
	ln     net.Listener

	mu       sync.Mutex
	conn     *websocket.Conn
	wmu      sync.Mutex
	handlers map[string]func(*codexReplayReq)
	calls    []codexReplayCall
	changed  chan struct{}
	serverID int
	queue    []map[string]any // thread/queue/list 回的条目
	// responses 是 daemon 对服务端请求（授权、提问）的回包，按请求 id。
	responses map[int]map[string]any
}

func loadCodexReplayFrames(t *testing.T, version string) map[string]json.RawMessage {
	t.Helper()
	f, err := os.Open(filepath.Join("testdata", "codex_appserver", "frames-"+version+".jsonl"))
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	out := map[string]json.RawMessage{}
	scan := bufio.NewScanner(f)
	scan.Buffer(make([]byte, 64<<10), 4<<20)
	for scan.Scan() {
		var row struct {
			Name string          `json:"name"`
			Msg  json.RawMessage `json:"msg"`
		}
		if err := json.Unmarshal(scan.Bytes(), &row); err != nil {
			t.Fatal(err)
		}
		out[row.Name] = row.Msg
	}
	if err := scan.Err(); err != nil {
		t.Fatal(err)
	}
	return out
}

func newCodexReplayServer(t *testing.T, version string) *codexReplayServer {
	t.Helper()
	dir, err := os.MkdirTemp("", "cxr")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = os.RemoveAll(dir) })
	s := &codexReplayServer{
		t: t, frames: loadCodexReplayFrames(t, version), sock: filepath.Join(dir, "s.sock"),
		thread: "thr-" + strings.ReplaceAll(t.Name(), "/", "-"), handlers: map[string]func(*codexReplayReq){}, changed: make(chan struct{}),
		responses: map[int]map[string]any{},
	}
	s.defaults()
	s.listen()
	return s
}

// listen 打开套接字。断线重起的用例关掉连接后，daemon 重起时会先删掉套接字文件，这里按需重新监听。
func (s *codexReplayServer) listen() {
	_ = os.Remove(s.sock)
	ln, err := net.Listen("unix", s.sock)
	if err != nil {
		s.t.Fatal(err)
	}
	s.ln = ln
	up := websocket.Upgrader{}
	srv := &http.Server{ReadHeaderTimeout: 5 * time.Second, Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		conn, err := up.Upgrade(w, r, nil)
		if err != nil {
			return
		}
		s.mu.Lock()
		s.conn = conn
		s.mu.Unlock()
		s.serve(conn)
	})}
	go func() { _ = srv.Serve(ln) }()
	s.t.Cleanup(func() { _ = srv.Close() })
}

func (s *codexReplayServer) defaults() {
	s.handle("initialize", func(r *codexReplayReq) { r.reply("initialize.result", nil) })
	s.handle("thread/start", func(r *codexReplayReq) { r.reply("thread/start.result", nil) })
	s.handle("thread/resume", func(r *codexReplayReq) { r.reply("thread/resume.result", nil) })
	s.handle("thread/name/set", func(r *codexReplayReq) { r.reply("thread/name/set.result", nil) })
	s.handle("thread/queue/list", func(r *codexReplayReq) {
		s.mu.Lock()
		data := append([]map[string]any{}, s.queue...)
		s.mu.Unlock()
		r.replyResult(map[string]any{"data": data, "nextCursor": nil})
	})
	s.handle("turn/interrupt", func(r *codexReplayReq) { r.reply("turn/interrupt.result", nil) })
}

func (s *codexReplayServer) handle(method string, fn func(*codexReplayReq)) {
	s.mu.Lock()
	s.handlers[method] = fn
	s.mu.Unlock()
}

func (s *codexReplayServer) serve(conn *websocket.Conn) {
	for {
		_, data, err := conn.ReadMessage()
		if err != nil {
			return
		}
		var msg struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
			Params map[string]any  `json:"params"`
		}
		if json.Unmarshal(data, &msg) != nil || len(msg.ID) == 0 {
			continue // 通知（initialized）
		}
		if msg.Method == "" {
			// 对服务端请求的回包：只有用户在网页上作答时 daemon 才会回。
			var resp map[string]any
			var id int
			if json.Unmarshal(data, &resp) == nil && json.Unmarshal(msg.ID, &id) == nil {
				s.mu.Lock()
				s.responses[id] = resp
				close(s.changed)
				s.changed = make(chan struct{})
				s.mu.Unlock()
			}
			continue
		}
		call := codexReplayCall{Method: msg.Method, Params: msg.Params}
		s.mu.Lock()
		s.calls = append(s.calls, call)
		close(s.changed)
		s.changed = make(chan struct{})
		fn := s.handlers[msg.Method]
		s.mu.Unlock()
		req := &codexReplayReq{srv: s, id: msg.ID, codexReplayCall: call}
		if fn == nil {
			req.replyError(-32601, "method not found")
			continue
		}
		fn(req)
	}
}

// render 取一帧并填入线程、轮与发送编号。
func (s *codexReplayServer) render(name string, vars map[string]string) map[string]any {
	s.t.Helper()
	raw, ok := s.frames[name]
	if !ok {
		s.t.Fatalf("帧库里没有 %q", name)
	}
	text := strings.ReplaceAll(string(raw), "$THREAD", s.thread)
	for k, v := range vars {
		text = strings.ReplaceAll(text, "$"+k, v)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(text), &out); err != nil {
		s.t.Fatal(err)
	}
	return out
}

func (s *codexReplayServer) write(v any) {
	s.mu.Lock()
	conn := s.conn
	s.mu.Unlock()
	if conn == nil {
		s.t.Error("回放服务还没有连接")
		return
	}
	s.wmu.Lock()
	defer s.wmu.Unlock()
	_ = conn.WriteJSON(v)
}

// push 推一条通知（或服务端请求）。服务端请求返回它的 id（通知返回 0）。
func (s *codexReplayServer) push(name string, vars map[string]string) int {
	msg := s.render(name, vars)
	id := 0
	if _, ok := msg["id"]; ok {
		s.mu.Lock()
		s.serverID++
		id = s.serverID
		msg["id"] = id
		s.mu.Unlock()
	}
	s.write(msg)
	return id
}

// resolve 推 serverRequest/resolved：codex 告诉所有连接「这个请求已经有人答了」。
func (s *codexReplayServer) resolve(id int) {
	msg := s.render("serverRequest/resolved", nil)
	msg["params"].(map[string]any)["requestId"] = id
	s.write(msg)
}

// waitResponse 等 daemon 对服务端请求 id 的回包。
func (s *codexReplayServer) waitResponse(id int) map[string]any {
	s.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		resp, ok := s.responses[id]
		ch := s.changed
		s.mu.Unlock()
		if ok {
			return resp
		}
		select {
		case <-ch:
		case <-deadline:
			s.t.Fatalf("没等到对服务端请求 %d 的回包", id)
		}
	}
}

// response 取回包（没有就是 nil）。
func (s *codexReplayServer) response(id int) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.responses[id]
}

func (r *codexReplayReq) reply(name string, vars map[string]string) {
	msg := r.srv.render(name, vars)
	msg["id"] = r.id
	r.srv.write(msg)
}

func (r *codexReplayReq) replyResult(result any) {
	r.srv.write(map[string]any{"id": r.id, "result": result})
}

func (r *codexReplayReq) replyError(code int, message string) {
	r.srv.write(map[string]any{"id": r.id, "error": map[string]any{"code": code, "message": message}})
}

func (r *codexReplayReq) str(key string) string {
	v, _ := r.Params[key].(string)
	return v
}

// callsOf 取出某个方法收到过的全部请求。
func (s *codexReplayServer) callsOf(method string) []codexReplayCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []codexReplayCall
	for _, c := range s.calls {
		if c.Method == method {
			out = append(out, c)
		}
	}
	return out
}

// waitCalls 等到某个方法收到 n 次请求。
func (s *codexReplayServer) waitCalls(method string, n int) []codexReplayCall {
	s.t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		s.mu.Lock()
		ch := s.changed
		s.mu.Unlock()
		if got := s.callsOf(method); len(got) >= n {
			return got
		}
		select {
		case <-ch:
		case <-deadline:
			s.t.Fatalf("%s 只收到 %d 次请求，等的是 %d 次", method, len(s.callsOf(method)), n)
		}
	}
}

// dropConn 断开当前连接（模拟 app-server 崩溃）。
func (s *codexReplayServer) dropConn() {
	s.mu.Lock()
	conn := s.conn
	s.conn = nil
	s.mu.Unlock()
	if conn != nil {
		_ = conn.Close()
	}
}

// startTurn 推一轮开始：状态变忙、turn/started，带编号时再推这条 userMessage（顺序同真实录制）。
func (s *codexReplayServer) startTurn(turn, client string) {
	s.push("status.active", nil)
	s.push("turn/started", map[string]string{"TURN": turn})
	if client != "" {
		s.push("item/completed.userMessage", map[string]string{"TURN": turn, "CLIENT": client})
	}
}

// endTurn 推一轮结束：真实 codex 先报线程空闲，再报 turn/completed。
func (s *codexReplayServer) endTurn(turn, status string) {
	s.push("status.idle", nil)
	s.push("turn/completed."+status, map[string]string{"TURN": turn})
}

// answerTurnStart 让 turn/start 按真实 codex 那样回包并开一轮。
func (s *codexReplayServer) answerTurnStart(turn string) {
	s.handle("turn/start", func(r *codexReplayReq) {
		r.reply("turn/start.result", map[string]string{"TURN": turn})
		s.startTurn(turn, r.str("clientUserMessageId"))
	})
}

type codexProtoTestRig struct {
	sup     *ProcSupervisor
	link    *RelayLink
	ps      *ptySession
	cs      *codexProtoSession
	srv     *codexReplayServer
	frames  chan wire.Frame
	cleanup func()
}

// newCodexProtoRig 起一个挂在回放 app-server 上的 codex 对话（不起真进程，其余与生产一致）。
func newCodexProtoRig(t *testing.T, version string) *codexProtoTestRig {
	t.Helper()
	srv := newCodexReplayServer(t, version)
	ctx, cancel := context.WithCancel(context.Background())
	frames := make(chan wire.Frame, 256)
	sup := NewProcSupervisor(ctx, &Config{}, func(f wire.Frame) {
		select {
		case frames <- f:
		default:
		}
	}, nil, zap.NewNop())
	sup.state = &sessionStateStore{path: filepath.Join(t.TempDir(), "sessions.json")}
	ws := t.TempDir()
	ps := newPTYSession(sup, "s-codex-proto", ttySpecFor("codex"), ws, &promptWriteRecorder{}, 100, 30)
	ps.convVendor = convproj.VendorCodex
	ps.convProj = convproj.New(convproj.Options{SessionID: ps.sessionID, Vendor: ps.convVendor, Sink: ps.onConvDelta})
	sup.mu.Lock()
	sup.sessions[ps.sessionID] = ps
	sup.sessMeta[ps.sessionID] = sessionMeta{agent: "codex", vendor: "codex", workspace: ws}
	sup.mu.Unlock()
	cs := newCodexProtoSession(sup, ps.sessionID, codexAppServerLaunch{Sock: srv.sock, Dir: ws}, codexThreadParams{Cwd: ws}, false)
	cs.spawn = func(ctx context.Context) (*codexAppServerProc, error) {
		if _, err := os.Stat(srv.sock); err != nil {
			srv.listen()
		}
		proc := &codexAppServerProc{exited: make(chan struct{})}
		if err := connectCodexAppServer(ctx, proc, srv.sock, cs.onNotify, cs.onRequest); err != nil {
			return nil, err
		}
		return proc, nil
	}
	startCtx, startCancel := context.WithTimeout(ctx, 10*time.Second)
	defer startCancel()
	threadID, err := cs.start(startCtx, "", "ws")
	if err != nil {
		t.Fatal(err)
	}
	if threadID != srv.thread {
		t.Fatalf("thread=%q want %q", threadID, srv.thread)
	}
	sup.mu.Lock()
	meta := sup.sessMeta[ps.sessionID]
	meta.archiveID = threadID // 与 proc_term 起会话时一致：根线程就是这条线程
	sup.sessMeta[ps.sessionID] = meta
	sup.mu.Unlock()
	ps.codexProto.Store(cs)
	// 与 bind 相同的装配，但夹具持有后台协程的退出信号，清理时等写入真正结束。
	cs.mu.Lock()
	cs.ps = ps
	cs.mu.Unlock()
	effectsDone, superviseDone := make(chan struct{}), make(chan struct{})
	go func() { defer close(effectsDone); cs.runEffects() }()
	go func() { defer close(superviseDone); cs.supervise() }()
	cleanup := sync.OnceFunc(func() {
		cs.close()
		cancel()
		<-superviseDone
		<-effectsDone
		closeFixtureEmulator(ps)
	})
	t.Cleanup(cleanup)
	link := &RelayLink{sup: sup, log: zap.NewNop(), send: make(chan linkItem, 32)}
	return &codexProtoTestRig{sup: sup, link: link, ps: ps, cs: cs, srv: srv, frames: frames, cleanup: cleanup}
}

func (r *codexProtoTestRig) dispatchDelivery(t *testing.T, cmd wire.TermDeliver) {
	t.Helper()
	cmd.SessionID = r.ps.sessionID
	frame, err := wire.NewFrame(wire.TypeTermDeliver, cmd)
	if err != nil {
		t.Fatal(err)
	}
	r.link.dispatch(frame)
}

func (r *codexProtoTestRig) deliver(cmd wire.TermDeliver) wire.TermDelivered {
	cmd.SessionID = r.ps.sessionID
	return r.sup.deliverOnce(cmd)
}

// waitState 等到协议会话满足条件。
func (r *codexProtoTestRig) waitState(t *testing.T, what string, pred func() bool) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	if !r.cs.waitFor(ctx, pred) {
		t.Fatalf("等不到：%s", what)
	}
}

// receipt 等这条送达后来补发的回执（轮末才送出的那几类）。
func (r *codexProtoTestRig) receipt(t *testing.T, id string) wire.TermDelivered {
	t.Helper()
	return r.receiptWithin(t, id, 5*time.Second)
}

func (r *codexProtoTestRig) receiptWithin(t *testing.T, id string, within time.Duration) wire.TermDelivered {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case f := <-r.frames:
			if f.Type != wire.TypeTermDelivered {
				continue
			}
			var d wire.TermDelivered
			if f.Decode(&d) == nil && d.DeliveryID == id {
				return d
			}
		case <-deadline:
			t.Fatalf("没等到 %s 的回执", id)
		}
	}
}

// linkReceipt 等经 RelayLink 上行的这条送达回执。
func (r *codexProtoTestRig) linkReceipt(t *testing.T, id string, within time.Duration) wire.TermDelivered {
	t.Helper()
	deadline := time.After(within)
	for {
		select {
		case f := <-r.link.send:
			if f.Type != wire.TypeTermDelivered {
				continue
			}
			var d wire.TermDelivered
			if f.Decode(&d) == nil && d.DeliveryID == id {
				return d
			}
		case <-deadline:
			t.Fatalf("没等到 %s 的回执", id)
		}
	}
}

// idlePred 给 waitFor 用（waitFor 持锁调用，不能再取锁）。
func (r *codexProtoTestRig) idlePred() bool {
	return r.cs.phase == codexPhaseIdle && r.cs.submitting == 0
}

// termWrites 是这段时间里写进终端的全部字节。
func (r *codexProtoTestRig) termWrites() string {
	rec := r.ps.be.(*promptWriteRecorder)
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var b strings.Builder
	for _, w := range rec.writes {
		b.WriteString(w.data)
	}
	return b.String()
}

func (r *codexProtoTestRig) busyTurn(t *testing.T, turn string) {
	t.Helper()
	r.srv.startTurn(turn, "")
	r.waitState(t, "进入忙", func() bool { return r.cs.turnID == turn })
}

func codexInputText(t *testing.T, c codexReplayCall) string {
	t.Helper()
	items, _ := c.Params["input"].([]any)
	for _, it := range items {
		m, _ := it.(map[string]any)
		if m["type"] == "text" {
			s, _ := m["text"].(string)
			return s
		}
	}
	t.Fatalf("请求里没有文字输入：%v", c.Params)
	return ""
}

func codexReplayVersions() []string { return []string{"0.161.0", "0.167.0"} }

func TestCodexTitleThreadNamesConversation(t *testing.T) {
	const user = "空闲时入队的一条"
	const title = "整理项目文档"
	const earlyTitle = "整理文档"
	const titleTurn = "title-turn"
	for _, tc := range []struct {
		name string
		code int
		want int
	}{
		{"early", 0, 2}, {"success", 0, 2}, {"retry", -32603, 2}, {"member", 0, 0}, {"unsupported", -32602, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := newCodexProtoRig(t, "0.167.0")
			for name, frame := range loadCodexReplayFrames(t, "0.170.0") {
				r.srv.frames[name] = frame
			}
			r.cs.mu.Lock()
			r.cs.autoTitle, r.cs.params.Model = tc.name != "member", "stub-model"
			r.cs.mu.Unlock()
			records := make(chan tuiCompletionRecord, 8)
			r.ps.convHookObserver = func(record tuiCompletionRecord) { records <- record }
			tailer := &codexPanelTailer{sess: r.ps, state: newCodexPanelState()}
			tailer.feed([]byte(`{"type":"response_item","payload":{"type":"message","role":"user","content":[{"type":"input_text","text":"` + user + `"}]}}` + "\n"))
			vars := func(n int) map[string]string {
				return map[string]string{"TITLE_THREAD": fmt.Sprintf("title-thread-%d", n), "TITLE_TURN": titleTurn, "TITLE_ITEM": "title-item"}
			}
			attempts := 0
			r.srv.handle("thread/start", func(q *codexReplayReq) {
				attempts++
				switch tc.code {
				case -32602:
					q.reply("title.thread/start.invalidParams", nil)
				case 0:
					q.reply("title.thread/start.result", vars(attempts))
				default:
					q.replyError(tc.code, "temporary error")
				}
			})
			r.srv.handle("turn/start", func(q *codexReplayReq) {
				q.reply("turn/start.result", map[string]string{"TURN": titleTurn})
				first := vars(1)
				if tc.name == "early" && q.str("threadId") == first["TITLE_THREAD"] {
					msg := r.srv.render("title.item/completed.agentMessage", first)
					msg["params"].(map[string]any)["item"].(map[string]any)["text"] = earlyTitle
					r.srv.write(msg)
					r.srv.push("title.turn/completed", first)
				}
			})
			r.srv.handle("thread/read", func(q *codexReplayReq) { q.replyResult(map[string]any{}) })
			checkAttempt := func(n int, early bool) {
				call := r.srv.waitCalls("thread/start", 1+n)[n]
				if call.Params["ephemeral"] != true || call.Params["sandbox"] != "read-only" ||
					call.Params["approvalPolicy"] != "never" || call.Params["model"] != "stub-model" {
					t.Fatalf("① 参数：%v", call.Params)
				}
				if tc.code != 0 {
					r.waitState(t, "记录失败", func() bool { return r.cs.title.failures == n && !r.cs.title.inflight })
					return
				}
				request := r.srv.waitCalls("turn/start", n)[n-1]
				prompt := codexInputText(t, request)
				if request.Params["threadId"] != vars(n)["TITLE_THREAD"] || !strings.Contains(prompt, user) {
					t.Fatalf("① 起名轮没有收到首条消息：%v", request)
				}
				if early && strings.Contains(prompt, "Latest assistant reply") {
					t.Fatalf("临时标题的提示词包含回复段落：%s", prompt)
				}
				if !early && !strings.Contains(prompt, "Latest assistant reply:\nYN stub got") {
					t.Fatalf("最终标题的提示词缺少主对话回复：%s", prompt)
				}
			}
			for i := 1; i <= 3; i++ {
				turn := fmt.Sprintf("main-%d", i)
				r.srv.startTurn(turn, "user")
				if i == 1 && tc.want > 0 {
					if tc.name == "early" {
						deadline := time.After(5 * time.Second)
					waitEarly:
						for {
							select {
							case f := <-r.frames:
								if f.Type != wire.TypeSessionAITitle {
									continue
								}
								var event wire.SessionAITitle
								if f.Decode(&event) != nil || event.Title != earlyTitle || event.Explicit || event.SessionID != r.ps.sessionID {
									t.Fatalf("临时标题错误：%s", f.Payload)
								}
								break waitEarly
							case <-deadline:
								t.Fatal("主对话结束前应收到临时标题")
							}
						}
					}
					checkAttempt(1, true)
				}
				r.srv.push("item/completed.agentMessage", map[string]string{"TURN": turn})
				r.srv.endTurn(turn, "completed")
				r.waitState(t, turn, func() bool { return r.cs.lastTurnEnd == turn })
				if i != 1 || tc.want < 2 {
					continue
				}
				checkAttempt(2, false)
				if tc.code != 0 {
					continue
				}
				if tc.name == "success" {
					r.srv.push("title.item/completed.agentMessage", vars(1))
					r.srv.push("title.turn/completed", vars(1))
				}
				r.srv.push("title.item/completed.agentMessage", vars(2))
				r.srv.push("title.turn/completed", vars(2))
				if err := r.cs.call(context.Background(), "thread/read", map[string]any{"threadId": r.srv.thread}, nil); err != nil {
					t.Fatal(err)
				}
				barrier := make(chan struct{})
				r.cs.effect(func() { close(barrier) })
				<-barrier
				for len(records) > 0 {
					if record := <-records; strings.HasPrefix(record.ThreadID, "title-thread-") || record.PromptID == titleTurn {
						t.Fatalf("④ 取名轮被当成主对话完成：%+v", record)
					}
				}
			}
			r.cs.mu.Lock()
			inflight, failures := r.cs.title.inflight, r.cs.title.failures
			r.cs.mu.Unlock()
			if got := len(r.srv.callsOf("thread/start")) - 1; got != tc.want || inflight {
				t.Fatalf("⑤/⑥/⑦ %s：起名请求 %d，要 %d，仍在途 %v", tc.name, got, tc.want, inflight)
			}
			wantTitles := 0
			if tc.want > 0 && tc.code == 0 {
				wantTitles = 1
				if failures != 0 {
					t.Fatalf("成功或取消的起名被计为失败：%d", failures)
				}
			}
			gotTitles := 0
			for len(r.frames) > 0 {
				f := <-r.frames
				var event wire.SessionAITitle
				if f.Type != wire.TypeSessionAITitle || f.Decode(&event) != nil {
					continue
				}
				if event.Title != "" && strings.HasPrefix(user, strings.TrimSuffix(event.Title, "…")) {
					t.Fatalf("③ 上报了首条原话：%+v", event)
				}
				if event.SessionID != r.ps.sessionID || event.Title != title || event.Explicit {
					t.Fatalf("最终标题错误：%+v", event)
				}
				gotTitles++
			}
			if gotTitles != wantTitles {
				t.Fatalf("② 上报最终标题 %d 次，预期 %d 次", gotTitles, wantTitles)
			}
		})
	}
}

func TestModelStopTurnEndsWithReason(t *testing.T) {
	waitFrame := func(t *testing.T, frames <-chan wire.Frame, typ wire.Type) wire.Frame {
		t.Helper()
		deadline := time.NewTimer(5 * time.Second)
		defer deadline.Stop()
		for {
			select {
			case f := <-frames:
				if f.Type == typ {
					return f
				}
			case <-deadline.C:
				t.Fatalf("没有收到 %s", typ)
			}
		}
	}
	noTurnDone := func(t *testing.T, frames <-chan wire.Frame) {
		t.Helper()
		timer := time.NewTimer(2 * tuiOutcomeArbitrationWindow)
		defer timer.Stop()
		for {
			select {
			case f := <-frames:
				if f.Type == wire.TypeTurnDone {
					t.Fatalf("不应再收轮：%s", f.Payload)
				}
			case <-timer.C:
				return
			}
		}
	}
	for _, mode := range []string{"login", "tool-use", "login-ok", "hook-first", "transcript-first"} {
		t.Run(mode, func(t *testing.T) {
			t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			frames := make(chan wire.Frame, 64)
			sup := NewProcSupervisor(ctx, &Config{}, func(f wire.Frame) { frames <- f }, nil, zap.NewNop())
			sup.SetTurnGenerationCapture(func(string) string { return "g-running" })
			const sid = "s-ceg-claude"
			ps := &ptySession{sessionID: sid, sup: sup}
			ps.configureConv("claude-code")
			sup.sessions[sid], sup.sessMeta[sid] = ps, sessionMeta{vendor: "claude-code"}
			path := filepath.Join(t.TempDir(), "outcomes.jsonl")
			if err := os.WriteFile(path, nil, 0600); err != nil {
				t.Fatal(err)
			}
			if mode == "login-ok" {
				t.Setenv(waitEventsSocketEnv, "")
				const payload = `{"hook_event_name":"Notification","notification_type":"auth_success","session_id":"ceg-native","message":"Claude Code login successful"}`
				runTUIEvent([]string{"--vendor", "claude-code", "--event-file", path, "--token", "test", "--signal", "login-ok", payload})
				sup.consumeTUICompletionFile(sid, "claude-code", path, "test", 0)
				var signal wire.SessionModelSignal
				if f := waitFrame(t, frames, wire.TypeSessionModelSignal); f.Decode(&signal) != nil || signal.Signal != wire.ModelSignalLoginOK || signal.SessionID != sid || signal.Vendor != "claude-code" {
					t.Fatalf("登录恢复帧错误：%s", f.Payload)
				}
				noTurnDone(t, frames)
				return
			}
			if err := sup.acceptArbiterInput(AcceptedInput{SessionID: sid, RunID: "run-ceg", Generation: "g-running"}, "claude-code"); err != nil {
				t.Fatal(err)
			}
			data, err := os.ReadFile(filepath.Join("testdata", "model_stop", "C1.jsonl"))
			if err != nil {
				t.Fatal(err)
			}
			at := time.Now().UTC().Add(time.Second)
			prompt := fmt.Sprintf(`{"type":"user","uuid":"ceg-prompt","promptId":"ceg-prompt-id","timestamp":%q,"message":{"content":"test prompt"}}`, at.Format(time.RFC3339Nano))
			row := strings.ReplaceAll(string(data), "2026-11-23T21:51:44.050Z", at.Add(time.Millisecond).Format(time.RFC3339Nano))
			wantState, wantReason := wire.ConvTurnDone, "model_error"
			if mode == "tool-use" {
				row = strings.ReplaceAll(row, `"stop_sequence"`, `"tool_use"`)
				row = strings.ReplaceAll(row, `"authentication_failed"`, `"invalid_request"`)
				wantState, wantReason = wire.ConvTurnRunning, ""
			}
			ps.queueConvLine(nativeLine{Data: []byte(prompt), Start: 0, End: int64(len(prompt))})
			ps.flushConvLines(true)
			hook, ok := normalizeVendorOutcome("claude-code", "failed", []byte(`{"hook_event_name":"StopFailure","session_id":"ceg-native","prompt_id":"ceg-prompt-id","error":"authentication_failed"}`))
			if !ok {
				t.Fatal("StopFailure 载荷未被识别")
			}
			if mode == "hook-first" {
				sup.reportTUIOutcome(sid, "claude-code", hook)
				waitFrame(t, frames, wire.TypeTurnDone)
			}
			ps.queueConvLine(nativeLine{Data: []byte(row), Start: int64(len(prompt)), End: int64(len(prompt) + len(row))})
			ps.flushConvLines(true)
			snap := ps.convProj.Snapshot(wire.ConvSnapshotRequest{})
			if snap.Turn == nil || snap.Turn.State != wantState || snap.Turn.EndReason != wantReason {
				t.Errorf("投影收轮应为 %s/%s，得到 %+v", wantState, wantReason, snap.Turn)
			}
			if mode == "login" || mode == "transcript-first" {
				var done wire.TurnDone
				if f := waitFrame(t, frames, wire.TypeTurnDone); f.Decode(&done) != nil || done.Generation != "g-running" || done.ModelStop == nil || done.ModelStop.Class != wire.ModelStopClassGeneral || done.ModelStop.Code != wire.ModelStopCodeLogin || done.ModelStop.Native != "authentication_failed" {
					t.Fatalf("登录过期没有收住正在运行的一轮：%s", f.Payload)
				}
				ps.queueConvLine(nativeLine{Data: []byte(row), Start: int64(len(prompt) + len(row)), End: int64(len(prompt) + 2*len(row))})
				ps.flushConvLines(true)
			}
			if mode == "transcript-first" {
				hook.Token = "test"
				if err := appendTUICompletionRecord(path, hook); err != nil {
					t.Fatal(err)
				}
				offset := sup.consumeTUICompletionFile(sid, "claude-code", path, hook.Token, 0)
				if offset == 0 {
					t.Error("重复的 StopFailure 必须推进文件游标")
				}
				noTurnDone(t, frames)
				stop, ok := normalizeVendorOutcome("claude-code", "completed", []byte(`{"hook_event_name":"Stop","session_id":"ceg-native","prompt_id":"background"}`))
				if !ok || !sup.reportTUIOutcome(sid, "claude-code", stop) {
					t.Fatal("无模型错误的后台 Stop 应照常上报")
				}
				var done wire.TurnDone
				if f := waitFrame(t, frames, wire.TypeTurnDone); f.Decode(&done) != nil || done.ModelStop != nil {
					t.Fatalf("普通 Stop 应收成正常轮末：%s", f.Payload)
				}
				if err := sup.withTUIInputEpoch(sid, ps, func() error { return nil }); err != nil {
					t.Fatal(err)
				}
				sup.consumeTUICompletionFile(sid, "claude-code", path, hook.Token, offset)
			}
			noTurnDone(t, frames)
		})
	}
	t.Run("codex-401", func(t *testing.T) {
		t.Setenv("KITE_DAEMON_CONF_FILE", filepath.Join(t.TempDir(), "daemon.json"))
		rig := newCodexProtoRig(t, "0.167.0")
		if err := rig.sup.bindArbiterRun(rig.ps.sessionID, "codex", "run-ceg", ""); err != nil {
			t.Fatal(err)
		}
		const turn = "ceg-codex-401"
		rig.busyTurn(t, turn)
		waitFrame(t, rig.frames, wire.TypeTurnStarted)
		rig.srv.push("status.idle", nil)
		message := rig.srv.render("turn/completed.interrupted", map[string]string{"TURN": turn})
		body := message["params"].(map[string]any)["turn"].(map[string]any)
		body["status"] = "failed"
		body["error"] = map[string]any{"message": "unexpected status 401 Unauthorized", "codexErrorInfo": "other"}
		rig.srv.write(message)
		var done wire.TurnDone
		if f := waitFrame(t, rig.frames, wire.TypeTurnDone); f.Decode(&done) != nil || done.ModelStop == nil || done.ModelStop.Class != wire.ModelStopClassGeneral || done.ModelStop.Code != wire.ModelStopCodeLogin {
			t.Fatalf("Codex 401 应归为需要登录：%s", f.Payload)
		}
		noTurnDone(t, rig.frames)
	})
}

func ensureCodexReplayVersion(t *testing.T, version string) {
	t.Helper()
	if !codexVersionSupportsAppServer(version) {
		t.Fatalf("回放版本 %s 低于最低支持版本 %s", version, wire.CodexAppServerMinVersion)
	}
}
