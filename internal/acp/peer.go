// Package acp implements the small, transport-level part of Agent Client Protocol that Kite
// needs: newline-delimited JSON-RPC 2.0 with concurrent calls and agent-to-client requests.
package acp

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
)

type Error struct {
	Code    int             `json:"code"`
	Message string          `json:"message"`
	Data    json.RawMessage `json:"data,omitempty"`
}

func (e *Error) Error() string {
	if e == nil {
		return ""
	}
	return fmt.Sprintf("ACP JSON-RPC error %d: %s", e.Code, e.Message)
}

type Request struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id,omitempty"`
	Method  string          `json:"method"`
	Params  json.RawMessage `json:"params,omitempty"`
}

type Response struct {
	Sequence uint64          `json:"-"`
	JSONRPC  string          `json:"jsonrpc"`
	ID       json.RawMessage `json:"id"`
	Result   json.RawMessage `json:"result,omitempty"`
	Error    *Error          `json:"error,omitempty"`
}

type RequestHandler func(context.Context, Request) (any, *Error)
type NotificationHandler func(string, json.RawMessage)

var ErrClosed = errors.New("ACP peer closed")

type Peer struct {
	in  io.WriteCloser
	out io.Reader

	writeMu sync.Mutex
	nextID  atomic.Int64
	readSeq atomic.Uint64
	mu      sync.Mutex
	pending map[string]*Pending
	closed  chan struct{}
	close   sync.Once

	onRequest      RequestHandler
	onNotification NotificationHandler

	// AfterRespond runs only after a response has been successfully written.
	// Set it before starting Serve.
	AfterRespond func(method string)

	// recent 记对端最近几帧的方法名（不含内容），供对端异常退出时的诊断日志用。
	recentMu sync.Mutex
	recent   []string
}

// recentFrames 是诊断记下的最近帧数。
const recentFrames = 8

func (p *Peer) noteFrame(name string) {
	p.recentMu.Lock()
	defer p.recentMu.Unlock()
	if len(p.recent) == recentFrames {
		copy(p.recent, p.recent[1:])
		p.recent = p.recent[:recentFrames-1]
	}
	p.recent = append(p.recent, name)
}

// RecentMethods 返回对端最近几帧的方法名（请求与通知是方法名，响应记作 "response"），从旧到新。
func (p *Peer) RecentMethods() []string {
	p.recentMu.Lock()
	defer p.recentMu.Unlock()
	return append([]string(nil), p.recent...)
}

func NewPeer(in io.WriteCloser, out io.Reader, onRequest RequestHandler, onNotification NotificationHandler) *Peer {
	return &Peer{
		in: in, out: out, pending: make(map[string]*Pending), closed: make(chan struct{}),
		onRequest: onRequest, onNotification: onNotification,
	}
}

// Serve owns the read side until EOF. Unknown notifications are intentionally ignored by the
// caller's handler; malformed protocol messages close the peer so pending calls fail promptly.
func (p *Peer) Serve(ctx context.Context) error {
	sc := bufio.NewScanner(p.out)
	sc.Buffer(make([]byte, 64*1024), 8<<20)
	for sc.Scan() {
		line := append([]byte(nil), sc.Bytes()...)
		if len(strings.TrimSpace(string(line))) == 0 {
			continue
		}
		var head struct {
			ID     json.RawMessage `json:"id"`
			Method string          `json:"method"`
		}
		if err := json.Unmarshal(line, &head); err != nil {
			p.noteFrame("malformed")
			p.shutdown()
			return fmt.Errorf("decode ACP JSON-RPC: %w", err)
		}
		if head.Method != "" {
			p.noteFrame(head.Method)
		} else {
			p.noteFrame("response")
		}
		sequence := p.readSeq.Add(1)
		switch {
		case head.Method != "" && len(head.ID) > 0:
			var req Request
			if err := json.Unmarshal(line, &req); err != nil {
				continue
			}
			go p.handleRequest(ctx, req)
		case head.Method != "":
			if p.onNotification != nil {
				var req Request
				if json.Unmarshal(line, &req) == nil {
					p.onNotification(req.Method, req.Params)
				}
			}
		default:
			var resp Response
			if json.Unmarshal(line, &resp) == nil {
				resp.Sequence = sequence
				p.deliver(resp)
			}
		}
	}
	p.shutdown()
	if err := sc.Err(); err != nil {
		return fmt.Errorf("read ACP JSON-RPC: %w", err)
	}
	return nil
}

func (p *Peer) handleRequest(ctx context.Context, req Request) {
	var result any
	var rpcErr *Error
	if p.onRequest == nil {
		rpcErr = &Error{Code: -32601, Message: "method not implemented"}
	} else {
		result, rpcErr = p.onRequest(ctx, req)
	}
	resp := map[string]any{"jsonrpc": "2.0", "id": req.ID}
	if rpcErr != nil {
		resp["error"] = rpcErr
	} else {
		resp["result"] = result
	}
	if p.write(resp) == nil && p.AfterRespond != nil {
		p.AfterRespond(req.Method)
	}
}

func (p *Peer) deliver(resp Response) {
	key := idKey(resp.ID)
	p.mu.Lock()
	pending := p.pending[key]
	p.mu.Unlock()
	if pending != nil && pending.received.CompareAndSwap(nil, &resp) {
		pending.ch <- resp
	}
}

// Pending 是一次已经发出的请求，等它的响应。
type Pending struct {
	p         *Peer
	key       string
	method    string
	ch        chan Response
	received  atomic.Pointer[Response]
	writeFrom uint64
}

// Received reports the response's sequence and success even after Wait consumes it.
func (pd *Pending) Received() (sequence uint64, success bool) {
	if pd != nil {
		if response := pd.received.Load(); response != nil {
			return response.Sequence, response.Error == nil
		}
	}
	return 0, false
}

// WriteFrom is the last frame already read when this request started writing.
func (pd *Pending) WriteFrom() uint64 { return pd.writeFrom }

// Send 写出一个请求但不等响应。返回错误只说明「写这一步」失败：整帧写入可能已经有部分字节到了对端，
// 调用方不能据此认定对端没收到（需要重发的地方必须自己判断）。写完之后用 Wait 等响应，或 Abandon 放弃。
func (p *Peer) Send(method string, params any) (*Pending, error) {
	id := p.nextID.Add(1)
	key := strconv.FormatInt(id, 10)
	pd := &Pending{p: p, key: key, method: method, ch: make(chan Response, 1)}
	p.mu.Lock()
	select {
	case <-p.closed:
		p.mu.Unlock()
		return nil, ErrClosed
	default:
	}
	p.pending[key] = pd
	p.mu.Unlock()
	if err := p.writeFrom(map[string]any{"jsonrpc": "2.0", "id": id, "method": method, "params": params}, &pd.writeFrom); err != nil {
		pd.Abandon()
		return nil, err
	}
	return pd, nil
}

// Abandon 不再等这个响应（之后到的响应被丢弃）。可重复调用。
func (pd *Pending) Abandon() {
	pd.p.mu.Lock()
	delete(pd.p.pending, pd.key)
	pd.p.mu.Unlock()
}

// Cancel asks the peer to give up on this request. Its response still arrives and is still awaited.
func (pd *Pending) Cancel() error {
	return pd.p.Notify("$/cancel_request", map[string]any{"requestId": json.RawMessage(pd.key)})
}

// Wait 等响应并把 result 解进 out；JSON-RPC 错误原样作为 *Error 返回。等完（无论成败）就放弃登记。
func (pd *Pending) Wait(ctx context.Context, out any) error {
	defer pd.Abandon()
	decode := func(resp Response) error {
		if resp.Error != nil {
			return resp.Error
		}
		if out == nil || len(resp.Result) == 0 || string(resp.Result) == "null" {
			return nil
		}
		if err := json.Unmarshal(resp.Result, out); err != nil {
			return fmt.Errorf("decode ACP %s response: %w", pd.method, err)
		}
		return nil
	}
	select {
	case resp := <-pd.ch:
		return decode(resp)
	case <-ctx.Done():
		return ctx.Err()
	case <-pd.p.closed:
		// 对端先发了响应、紧接着关管道：响应已经在通道里就算收到。
		select {
		case resp := <-pd.ch:
			return decode(resp)
		default:
		}
		return ErrClosed
	}
}

func (p *Peer) Call(ctx context.Context, method string, params any, out any) error {
	pd, err := p.Send(method, params)
	if err != nil {
		return err
	}
	return pd.Wait(ctx, out)
}

func (p *Peer) Notify(method string, params any) error {
	return p.write(map[string]any{"jsonrpc": "2.0", "method": method, "params": params})
}

func (p *Peer) Close() error {
	p.shutdown()
	if p.in != nil {
		return p.in.Close()
	}
	return nil
}

func (p *Peer) Done() <-chan struct{} { return p.closed }

func (p *Peer) write(v any) error {
	return p.writeFrom(v, nil)
}

func (p *Peer) writeFrom(v any, after *uint64) error {
	data, err := json.Marshal(v)
	if err != nil {
		return err
	}
	p.writeMu.Lock()
	defer p.writeMu.Unlock()
	select {
	case <-p.closed:
		return ErrClosed
	default:
	}
	if after != nil {
		*after = p.readSeq.Load()
	}
	_, err = p.in.Write(append(data, '\n'))
	return err
}

func (p *Peer) shutdown() { p.close.Do(func() { close(p.closed) }) }

func idKey(raw json.RawMessage) string {
	var n int64
	if json.Unmarshal(raw, &n) == nil {
		return strconv.FormatInt(n, 10)
	}
	var s string
	if json.Unmarshal(raw, &s) == nil {
		return s
	}
	return string(raw)
}
