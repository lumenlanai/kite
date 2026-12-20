package relay

import (
	"bytes"
	"context"
	"crypto/ed25519"
	"crypto/rand"
	"encoding/base64"
	"encoding/json"
	"encoding/pem"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func newSSHFixture(t *testing.T, password string, expectedKey ssh.PublicKey) (net.Listener, *atomic.Int64) {
	t.Helper()
	_, hostKey, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	host, err := ssh.NewSignerFromKey(hostKey)
	if err != nil {
		t.Fatal(err)
	}
	count := &atomic.Int64{}
	config := &ssh.ServerConfig{
		PasswordCallback: func(c ssh.ConnMetadata, value []byte) (*ssh.Permissions, error) {
			count.Add(1)
			if c.User() != "operator" || string(value) != password {
				return nil, io.ErrUnexpectedEOF
			}
			return &ssh.Permissions{Extensions: map[string]string{"fixture-auth": "password"}}, nil
		},
		PublicKeyCallback: func(c ssh.ConnMetadata, key ssh.PublicKey) (*ssh.Permissions, error) {
			count.Add(1)
			if c.User() != "operator" || expectedKey == nil || !bytes.Equal(key.Marshal(), expectedKey.Marshal()) {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, nil
		},
	}
	config.AddHostKey(host)
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = listener.Close() })
	go func() {
		for {
			conn, err := listener.Accept()
			if err != nil {
				return
			}
			go serveSSHFixture(conn, config, password)
		}
	}()
	return listener, count
}

func serveSSHFixture(raw net.Conn, config *ssh.ServerConfig, password string) {
	defer raw.Close()
	_ = raw.SetDeadline(time.Now().Add(15 * time.Second))
	conn, incoming, requests, err := ssh.NewServerConn(raw, config)
	if err != nil {
		return
	}
	defer conn.Close()
	go ssh.DiscardRequests(requests)
	for request := range incoming {
		if request.ChannelType() != "session" {
			_ = request.Reject(ssh.UnknownChannelType, "fixture")
			continue
		}
		channel, sessionRequests, err := request.Accept()
		if err != nil {
			return
		}
		defer channel.Close()
		for msg := range sessionRequests {
			ok := msg.Type == "pty-req" || msg.Type == "shell" || msg.Type == "window-change" || msg.Type == "exec"
			if msg.WantReply {
				_ = msg.Reply(ok, nil)
			}
			if msg.Type == "exec" {
				go ssh.DiscardRequests(sessionRequests)
				go sshFixtureExec(channel, msg.Payload, password)
				break
			}
			if msg.Type != "shell" {
				continue
			}
			if password != "" && conn.Permissions != nil && conn.Permissions.Extensions["fixture-auth"] == "password" {
				n := len(password) / 2
				_, _ = io.WriteString(channel, password[:n])
				_, _ = io.WriteString(channel, password[n:]+"\n")
			}
			buf := make([]byte, 128)
			for {
				n, err := channel.Read(buf)
				if err != nil {
					return
				}
				if string(buf[:n]) == "exit\n" {
					_, _ = channel.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{0}))
					return
				}
				_, _ = channel.Write(buf[:n])
			}
		}
	}
}

// sshFixtureExec serves delegated commands: "sleep" waits, "leak" echoes the password across
// two writes, both streams and the 64 KiB tail boundary; anything else prints "ran:<command>".
func sshFixtureExec(ch ssh.Channel, payload []byte, password string) {
	defer ch.Close()
	var req struct{ Command string }
	_ = ssh.Unmarshal(payload, &req)
	status := uint32(3)
	switch half := len(password) / 2; req.Command {
	case "sleep":
		time.Sleep(1500 * time.Millisecond)
		status = 0
	case "leak":
		_, _ = ch.Write(bytes.Repeat([]byte("x"), 64*1024-half))
		_, _ = io.WriteString(ch, password[:half])
		_, _ = io.WriteString(ch.Stderr(), password)
		_, _ = io.WriteString(ch, password[half:]+"\n")
	default:
		_, _ = io.WriteString(ch, "ran:"+req.Command+"\n")
	}
	_, _ = ch.SendRequest("exit-status", false, ssh.Marshal(struct{ Status uint32 }{status}))
}

func sshFixtureApp(t *testing.T, listener net.Listener) (*App, *gin.Engine, string) {
	t.Helper()
	pg, done := openTestMySQL(t, mysqlDSN(t))
	t.Cleanup(done)
	a := newTestApp()
	a.sshDB = pg.db
	// Declare the same feature as the production solo plugin while keeping a
	// test web identity and an in-memory session projection on this fixture.
	feature := &soloPlugin{}
	a.sshServersOn = feature.SSHServers()
	key := base64.StdEncoding.EncodeToString(bytes.Repeat([]byte{3}, 32))
	var err error
	a.box, err = NewSecretBox(key, key)
	if err != nil {
		t.Fatal(err)
	}
	a.sshResolveIP = func(_ context.Context, _, host string) ([]netip.Addr, error) {
		if host != "fixture.test" {
			return nil, &net.DNSError{Err: "unknown fixture"}
		}
		return []netip.Addr{netip.MustParseAddr("192.168.56.12")}, nil
	}
	a.sshDialContext = func(ctx context.Context, network, addr string) (net.Conn, error) {
		if addr != "192.168.56.12:22" {
			return nil, &net.AddrError{Err: "unexpected test target", Addr: addr}
		}
		return (&net.Dialer{}).DialContext(ctx, network, listener.Addr().String())
	}
	actor := "ssh-test-" + ids.RandomHex(6)
	router := gin.New()
	identity := func(c *gin.Context) {
		c.Set(ext.CtxActor, actor)
		c.Set(ext.CtxIdentity, Identity{Actor: actor})
	}
	a.mountSSHServerRoutes(router.Group("/v1", identity))
	t.Cleanup(func() {
		for _, h := range a.hostedSessions(actor, "") {
			h.closeWith("closed")
		}
		ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
		defer cancel()
		_, _ = pg.db.ExecContext(ctx, "DELETE FROM ssh_credentials WHERE created_by=?", actor)
		_, _ = pg.db.ExecContext(ctx, "DELETE FROM ssh_servers WHERE created_by=?", actor)
	})
	return a, router, actor
}

func sshFixtureRequest(t *testing.T, r *gin.Engine, method, path string, body any, status int, reply any) {
	t.Helper()
	p, err := json.Marshal(body)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(p))
	req.Header.Set("Content-Type", "application/json")
	resp := httptest.NewRecorder()
	r.ServeHTTP(resp, req)
	if resp.Code != status {
		t.Fatalf("%s %s: status=%d body=%s", method, path, resp.Code, resp.Body.String())
	}
	if reply != nil && json.Unmarshal(resp.Body.Bytes(), reply) != nil {
		t.Fatalf("decode response to %s %s", method, path)
	}
}

func sshFixtureFrame(t *testing.T, web *wsConn, kind wire.Type, payload any) wire.Frame {
	t.Helper()
	timeout := time.NewTimer(4 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case msg := <-web.send:
			if msg.json.Type == kind {
				if payload != nil && msg.json.Decode(payload) != nil {
					t.Fatalf("decode fixture frame %s", kind)
				}
				return msg.json
			}
		case <-timeout.C:
			t.Fatalf("missing fixture frame %s", kind)
		}
	}
}

func TestPersonalSSHTerminalPasswordAndKey(t *testing.T) {
	pub, private, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	key, err := ssh.NewPublicKey(pub)
	if err != nil {
		t.Fatal(err)
	}
	const passphrase = "fixture-key-passphrase-123"
	pemKey, err := ssh.MarshalPrivateKeyWithPassphrase(private, "fixture", []byte(passphrase))
	if err != nil {
		t.Fatal(err)
	}
	const password = "fixture-password-1234"
	listener, attempts := newSSHFixture(t, password, key)
	a, router, actor := sshFixtureApp(t, listener)
	off := gin.New()
	(&App{}).mountSSHServerRoutes(off.Group("/v1"))
	sshFixtureRequest(t, off, http.MethodGet, wire.SSHServersPath, nil, http.StatusNotFound, nil)
	web := fakeWebConn(actor, false)
	web.userWeb = true
	a.hub.addWeb(web)
	for _, method := range []string{"password", "key"} {
		t.Run(method, func(t *testing.T) {
			var server wire.SSHServerView
			sshFixtureRequest(t, router, http.MethodPost, wire.SSHServersPath, wire.SSHServerCreateRequest{
				Scope: wire.SSHServerScope{Kind: "personal"}, IdempotencyKey: method,
				Name: "fixture " + method, Host: "fixture.test", Port: 22, Username: "operator", AuthMethod: method,
			}, http.StatusOK, &server)
			path := wire.SSHServersPath + "/" + server.ServerID
			cred := wire.SSHServerCredentialRequest{AuthMethod: method, ExpectedVersion: server.Version}
			if method == "password" {
				cred.Password = password
			} else {
				cred.PrivateKey, cred.Passphrase = string(pem.EncodeToMemory(pemKey)), passphrase
			}
			sshFixtureRequest(t, router, http.MethodPut, path+"/credential", cred, http.StatusOK, nil)
			open := func(requestID string) {
				t.Helper()
				a.handleWebCommandCtx(actor, "", "", web, mustFrame(t, wire.TypeSessionStart,
					wire.SessionStart{ServerID: server.ServerID, Kind: wire.SessionKindSSH, RequestID: requestID}))
			}
			before := attempts.Load()
			open("unverified")
			var refused wire.SessionError
			sshFixtureFrame(t, web, wire.TypeSessionError, &refused)
			if refused.Code != "ssh_host_key_unverified" || refused.RequestID != "unverified" ||
				refused.HostKey == nil || refused.HostKey.Algorithm != ssh.KeyAlgoED25519 || attempts.Load() != before {
				t.Fatalf("first connection reached authentication or returned wrong identity: %+v", refused)
			}
			sshFixtureRequest(t, router, http.MethodPost, path+"/host-key", wire.SSHServerHostKeyRequest{
				ExpectedVersion: server.Version + 1, Algorithm: refused.HostKey.Algorithm, Fingerprint: refused.HostKey.Fingerprint,
			}, http.StatusOK, &server)

			var previous string
			for i := 0; i < 2; i++ {
				open("trusted-" + strconv.Itoa(i))
				var started wire.SessionStarted
				sshFixtureFrame(t, web, wire.TypeSessionStarted, &started)
				if started.SessionID == "" || started.SessionID == previous || started.Target == nil ||
					started.Target.Name != server.Name || started.Target.User != "operator" ||
					started.Target.Address != "fixture.test:22" || started.ServerID != server.ServerID {
					t.Fatalf("unexpected terminal: %+v", started)
				}
				previous = started.SessionID
				other := fakeWebConn("another-member", false)
				for _, typ := range []wire.Type{wire.TypeTermSnapshotReq, wire.TypeTermInput, wire.TypeSessionKill} {
					a.handleWebCommandCtx("another-member", "", "", other, mustFrame(t, typ, map[string]string{
						"sessionId": started.SessionID, "dataB64": base64.StdEncoding.EncodeToString([]byte("exit\n")),
					}))
				}
				if len(a.webSessionsForActor("another-member")) != 0 {
					t.Fatal("foreign member could list a terminal")
				}
				_, err = a.sessionToolRead(context.Background(), "another-member", sessiontools.Screen,
					json.RawMessage(`{"sessionId":"`+started.SessionID+`"}`))
				if err == nil || err.Error() != "not_found" {
					t.Fatalf("foreign member could read terminal: %v", err)
				}
				for _, line := range []string{"line-one\n", "line-two\n", "exit\n"} {
					if line == "line-two\n" {
						a.handleWebBinary(actor, web, wire.EncodeTermInputBinary(started.SessionID, []byte(line)))
					} else if code := a.routeWebTermInput(actor, web, wire.TermInput{SessionID: started.SessionID,
						DataB64: base64.StdEncoding.EncodeToString([]byte(line))}); code != "" {
						t.Fatalf("input failed: %s", code)
					}
					if line != "exit\n" {
						for {
							var data wire.TermOutput
							sshFixtureFrame(t, web, wire.TypeTermOutput, &data)
							p, err := base64.StdEncoding.DecodeString(data.DataB64)
							if err != nil || bytes.Contains(p, []byte(password)) {
								t.Fatal("invalid or unredacted output")
							}
							if strings.Contains(string(p), line) {
								break
							}
						}
					}
				}
				var ended wire.SessionDone
				sshFixtureFrame(t, web, wire.TypeSessionDone, &ended)
				if ended.SessionID != started.SessionID || ended.Code != "exited" || ended.ExitStatus == nil || *ended.ExitStatus != 0 {
					t.Fatalf("unexpected terminal exit: %+v", ended)
				}
			}
		})
	}
}

type markedHostedTerminal struct {
	ext.RelayPlugin
	output chan []byte
	done   chan ext.HostedTerminalExit
}

func (b *markedHostedTerminal) Claims(id string) bool { return id == "team-host-1" }
func (b *markedHostedTerminal) Authorize(context.Context, string, string, bool) *ext.Denial {
	return nil
}
func (b *markedHostedTerminal) Open(context.Context, ext.HostedTerminalRequest) (ext.HostedTerminal, *ext.Denial) {
	return b, nil
}
func (b *markedHostedTerminal) Output() <-chan []byte               { return b.output }
func (b *markedHostedTerminal) Done() <-chan ext.HostedTerminalExit { return b.done }
func (b *markedHostedTerminal) Write([]byte) error                  { return nil }
func (b *markedHostedTerminal) Resize(int, int) error               { return nil }
func (b *markedHostedTerminal) Close() error                        { return nil }
func (b *markedHostedTerminal) Target() wire.TerminalTarget {
	return wire.TerminalTarget{Kind: "host", Name: "Team host", Address: "team.test:2222"}
}

func TestHostedTerminalPushesLastCommandWithoutWatchingOutput(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := newTestApp()
		a.fleetCoalescer = nil // Observe each requested fleet update without its unrelated global batching.
		backend := &markedHostedTerminal{output: make(chan []byte), done: make(chan ext.HostedTerminalExit, 1)}
		a.plugins = []ext.RelayPlugin{backend}
		const actor = "terminal-owner"
		web := fakeWebConn(actor, false)
		web.userWeb = true
		web.setTermWatch(nil)
		a.hub.addWeb(web)
		foreign := fakeWebConn("another-user", false)
		foreign.userWeb = true
		a.hub.addWeb(foreign)

		a.handleWebCommandCtx(actor, "", "", web, mustFrame(t, wire.TypeSessionStart,
			wire.SessionStart{ServerID: "team-host-1", Kind: wire.SessionKindShell, RequestID: "open-terminal"}))
		var started wire.SessionStarted
		sshFixtureFrame(t, web, wire.TypeSessionStarted, &started)
		defer a.closeHostedSessionAs(actor, started.SessionID)
		sshFixtureFrame(t, web, wire.TypeFleetSnapshot, nil)

		drain := func(c *wsConn) []Session {
			t.Helper()
			var updates []Session
			for len(c.send) != 0 {
				msg := <-c.send
				if msg.json.Type != wire.TypeFleetSnapshot {
					t.Fatalf("unexpected frame without watching PTY output: %s", msg.json.Type)
				}
				var fleet fleetSnapshot
				if err := msg.json.Decode(&fleet); err != nil {
					t.Fatal(err)
				}
				updates = append(updates, fleet.Sessions...)
			}
			return updates
		}

		backend.output <- []byte("\x1b]633;E;curl -H 'Authorization: Bearer xxx';nonce\x1b")
		synctest.Wait()
		if got := drain(web); len(got) != 0 {
			t.Fatalf("incomplete marker updated the fleet: %+v", got)
		}
		backend.output <- []byte("\\\x1b]133;C\a")
		synctest.Wait()
		first := drain(web)
		if len(first) != 1 || first[0].ID != started.SessionID || first[0].LastCommand == nil ||
			first[0].LastCommand.Text != "curl -H 'Authorization: Bearer [REDACTED:bearer]'" || !first[0].LastCommand.Running {
			t.Fatalf("running command fleet updates: %+v", first)
		}

		backend.output <- []byte("\x1b]133;D;5\a\x1b]633;E;pwd;nonce\a\x1b]133;C\a\x1b]133;D;0\a")
		synctest.Wait()
		if got := drain(web); len(got) != 0 {
			t.Fatalf("fleet received extra command updates inside the same second: %+v", got)
		}
		time.Sleep(time.Second)
		synctest.Wait()
		final := drain(web)
		if len(final) != 1 || final[0].ID != started.SessionID || final[0].LastCommand == nil ||
			final[0].LastCommand.Text != "pwd" || final[0].LastCommand.Running ||
			final[0].LastCommand.ExitCode == nil || *final[0].LastCommand.ExitCode != 0 {
			t.Fatalf("completed command updates after quiet PTY: %+v", final)
		}
		if got := drain(foreign); len(got) != 0 {
			t.Fatalf("foreign fleet exposed the hosted terminal: %+v", got)
		}

		a.handleWebCommandCtx(actor, "", "", web, mustFrame(t, wire.TypeSessionKill, wire.SessionKill{SessionID: started.SessionID}))
		sshFixtureFrame(t, web, wire.TypeSessionDone, nil)
		var ended fleetSnapshot
		sshFixtureFrame(t, web, wire.TypeFleetSnapshot, &ended)
		if len(ended.Sessions) != 1 || ended.Sessions[0].EndedAt == nil || ended.Sessions[0].LastCommand != nil {
			t.Fatalf("ended fleet retained command state: %+v", ended.Sessions)
		}
		if got := a.buildFleetSnapshotForKeeping(nil, actor, 0, false); len(got.Sessions) != 0 {
			t.Fatalf("ended terminal remained in a fleet with no history window: %+v", got.Sessions)
		}
		page := historyWebPage(t, historyTestRouter(a, actor), "", 20)
		if len(page.Items) != 1 || page.Items[0].Kind != "shell" || page.Items[0].ServerID != "team-host-1" || page.Items[0].MachineID != "" {
			t.Fatalf("terminal history without a fleet entry: %+v", page.Items)
		}
		stored, _, _ := a.sessions.TermSnapshotOf(started.SessionID)
		data, err := base64.StdEncoding.DecodeString(stored)
		if err != nil || !bytes.Contains(data, []byte("\x1b]133;D;0\a")) || bytes.Contains(data, []byte("\x1b]633;E;")) {
			t.Fatalf("stored terminal stream did not drop OSC command text: %q (%v)", data, err)
		}
	})
}
