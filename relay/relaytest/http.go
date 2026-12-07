// Package relaytest contains HTTP and frame fixtures shared by relay plugin tests.
package relaytest

import (
	"bytes"
	"encoding/json"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gorilla/websocket"

	"github.com/lumenlanai/kite/wire"
)

type Client struct {
	handler http.Handler
	bearer  string
}

func HTTP(handler http.Handler, bearer string) Client {
	return Client{handler: handler, bearer: bearer}
}

func (c Client) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	if c.bearer != "" {
		r.Header.Set("Authorization", "Bearer "+c.bearer)
	}
	c.handler.ServeHTTP(w, r)
}

func (c Client) Request(method, path string, body any) *httptest.ResponseRecorder {
	raw, err := json.Marshal(body)
	if err != nil {
		panic(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(raw))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	c.ServeHTTP(w, req)
	return w
}
func (c Client) Tool(t *testing.T, name string, args, out any) bool {
	t.Helper()
	response := c.Request(http.MethodPost, "/v1/mcp", map[string]any{"jsonrpc": "2.0", "id": 1, "method": "tools/call",
		"params": map[string]any{"name": name, "arguments": args}})
	var rpc struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
	}
	if response.Code != http.StatusOK || json.Unmarshal(response.Body.Bytes(), &rpc) != nil || len(rpc.Result.Content) == 0 {
		t.Fatalf("MCP %s returned HTTP %d or missing tool result", name, response.Code)
	}
	if out != nil && !rpc.Result.IsError && json.Unmarshal([]byte(rpc.Result.Content[0].Text), out) != nil {
		t.Fatalf("MCP %s returned an invalid result", name)
	}
	return !rpc.Result.IsError
}

func (c Client) AgentBearer(t *testing.T, name string, scopes ...string) string {
	t.Helper()
	res := c.Request(http.MethodPost, "/v1/agent-auth/credentials", map[string]any{"name": name, "scopes": scopes, "days": 7})
	var grant struct {
		AccessToken string `json:"access_token"`
	}
	if err := json.Unmarshal(res.Body.Bytes(), &grant); err != nil || res.Code != http.StatusCreated || !strings.HasPrefix(grant.AccessToken, "kat_") {
		t.Fatalf("issue agent credential: HTTP %d, err=%v", res.Code, err)
	}
	return grant.AccessToken
}

func (c Client) SeedMachine(t *testing.T, machineID string) string {
	t.Helper()
	res := c.Request(http.MethodPost, "/v1/machines/enroll", map[string]string{"machineId": machineID})
	var enrolled struct{ Token string }
	if err := json.Unmarshal(res.Body.Bytes(), &enrolled); err != nil || res.Code != http.StatusOK || enrolled.Token == "" {
		t.Fatalf("enroll %s: HTTP %d, err=%v", machineID, res.Code, err)
	}
	return enrolled.Token
}

func (c Client) SeedDaemon(t *testing.T, machineID string, hello wire.Hello) *Peer {
	t.Helper()
	token := c.SeedMachine(t, machineID)
	peer := HTTP(c.handler, token).Daemon(t)
	peer.Send(t, Frame(t, wire.TypeHello, hello))
	peer.Expect(t, wire.TypeHelloAck)
	return peer
}

type peerFrame struct {
	kind int
	body []byte
	err  error
}

type Peer struct {
	conn      *websocket.Conn
	incoming  chan peerFrame
	done      chan struct{}
	closeOnce sync.Once
}

func (c Client) connect(t *testing.T, path string) *Peer {
	t.Helper()
	server := httptest.NewServer(c.handler)
	t.Cleanup(server.Close)
	h := http.Header{"Authorization": {"Bearer " + c.bearer}}
	conn, response, err := websocket.DefaultDialer.DialContext(t.Context(), "ws"+strings.TrimPrefix(server.URL, "http")+path, h)
	if err != nil {
		if response != nil {
			response.Body.Close()
			t.Fatalf("connect %s: HTTP %d: %v", path, response.StatusCode, err)
		}
		t.Fatal(err)
	}
	peer := &Peer{conn: conn, incoming: make(chan peerFrame, 32), done: make(chan struct{})}
	go peer.read()
	t.Cleanup(peer.Close)
	return peer
}
func (c Client) Web(t *testing.T) *Peer {
	t.Helper()
	return c.connect(t, "/v1/web/connect")
}
func (c Client) Daemon(t *testing.T) *Peer {
	t.Helper()
	return c.connect(t, "/v1/daemon/connect")
}
func (p *Peer) read() {
	defer close(p.incoming)
	for {
		kind, body, err := p.conn.ReadMessage()
		select {
		case p.incoming <- peerFrame{kind: kind, body: body, err: err}:
		case <-p.done:
			return
		}
		if err != nil {
			return
		}
	}
}

func (p *Peer) Close() {
	p.closeOnce.Do(func() {
		close(p.done)
		_ = p.conn.Close()
	})
}
func (p *Peer) Send(t *testing.T, frame wire.Frame) {
	t.Helper()
	if err := p.conn.WriteJSON(frame); err != nil {
		t.Fatal(err)
	}
}
func (p *Peer) SendBinary(t *testing.T, body []byte) {
	t.Helper()
	if err := p.conn.WriteMessage(websocket.BinaryMessage, body); err != nil {
		t.Fatal(err)
	}
}

func (p *Peer) readUntil(deadline time.Time) (peerFrame, error) {
	timer := time.NewTimer(time.Until(deadline))
	defer timer.Stop()
	select {
	case message, ok := <-p.incoming:
		if !ok {
			return peerFrame{}, net.ErrClosed
		}
		return message, message.err
	case <-timer.C:
		return peerFrame{}, os.ErrDeadlineExceeded
	}
}

func (p *Peer) ReadUntil(deadline time.Time) (wire.Frame, error) {
	message, err := p.readUntil(deadline)
	if err != nil {
		return wire.Frame{}, err
	}
	if message.kind != websocket.TextMessage {
		return wire.Frame{}, errors.New("relaytest: expected a text frame")
	}
	var frame wire.Frame
	err = json.Unmarshal(message.body, &frame)
	return frame, err
}

func (p *Peer) ReadBinary(t *testing.T) []byte {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for {
		message, err := p.readUntil(deadline)
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return nil
		}
		if err != nil {
			t.Fatal(err)
		}
		if message.kind == websocket.BinaryMessage {
			return message.body
		}
	}
}

func (p *Peer) Drain(t *testing.T, quiet time.Duration) []wire.Frame {
	t.Helper()
	var frames []wire.Frame
	for {
		frame, err := p.ReadUntil(time.Now().Add(quiet))
		if errors.Is(err, os.ErrDeadlineExceeded) {
			return frames
		}
		if err != nil {
			t.Fatalf("drain peer: %v", err)
		}
		frames = append(frames, frame)
	}
}

func (p *Peer) Expect(t *testing.T, typ wire.Type) wire.Frame {
	t.Helper()
	f, err := p.ReadUntil(time.Now().Add(3 * time.Second))
	if err != nil || f.Type != typ {
		t.Fatalf("want frame %s, got %s: %v", typ, f.Type, err)
	}
	return f
}
func Frame(t *testing.T, typ wire.Type, payload any) wire.Frame {
	t.Helper()
	f, err := wire.NewFrame(typ, payload)
	if err != nil {
		t.Fatalf("NewFrame %s: %v", typ, err)
	}
	return f
}

func ServerJSON(t *testing.T, handler http.Handler, actor, source, method, path string, body any) *httptest.ResponseRecorder {
	t.Helper()
	var data string
	switch value := body.(type) {
	case nil:
	case string:
		data = value
	case []byte:
		data = string(value)
	default:
		encoded, err := json.Marshal(value)
		if err != nil {
			t.Fatal(err)
		}
		data = string(encoded)
	}
	request := httptest.NewRequest(method, path, strings.NewReader(data))
	request.Header.Set("Content-Type", "application/json")
	if actor != "" {
		request.Header.Set("Authorization", "Bearer "+actor)
	}
	if source != "" {
		request.RemoteAddr = source
	}
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, request)
	return response
}
