package relay

import (
	"context"
	"encoding/base64"
	"errors"
	"net"
	"strconv"
	"sync"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/termmark"
	"github.com/lumenlanai/kite/wire"
)

const (
	hostedBufferBytes = 256 * 1024
	hostedIdleTimeout = 30 * time.Minute
)

type hostedTerminalState struct {
	mu       sync.Mutex
	sessions map[string]*hostedSession
	failures map[string][]time.Time
	runs     map[string]*sshRunRecord
	approved map[string]sshApproval // decision id → approved, not yet used
	ledger   map[string]time.Time   // agent × server × member → end of the 30-minute window
}

type hostedSession struct {
	id, actor, server, kind string
	operator                string // delegated session: the agent; empty for a person's terminal
	backend                 ext.HostedTerminal
	exec                    *sshExecTerminal
	provider                ext.HostedTerminalProvider
	ssh                     *sshOpenConnection
	output                  *secretguard.Stream
	marks                   termmark.Tracker // owned by the backend output loop

	mu           sync.Mutex
	requestClose chan string
	activity     chan struct{}
	data         []byte
	start        int
	seq          int64
	cols, rows   int
}

func (a *App) HostedTerminals() ext.HostedTerminalHost { return hostedTerminalHost{a} }

type hostedTerminalHost struct{ a *App }

func (h hostedTerminalHost) ReauthorizeMember(actor string) {
	h.a.reauthorizeHostedTerminals(actor, "")
}

func (h hostedTerminalHost) ReauthorizeServer(server string) {
	h.a.reauthorizeHostedTerminals("", server)
}

func (a *App) hostedTerminalAccess(actor, id string) (visible, writable bool) {
	s, ok := a.sessions.Get(id)
	if !ok || s.MachineID != "" || s.ServerID == "" || isDevEscapeActor(actor) || s.StartedBy != actor {
		return false, false
	}
	return true, s.Operator == ""
}

func (a *App) isHostedTerminal(id string) bool {
	s, ok := a.sessions.Get(id)
	return ok && s.MachineID == "" && s.ServerID != ""
}

func (a *App) hostedSession(id string) *hostedSession {
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	return a.hostedTerms.sessions[id]
}

func (a *App) hostedSessions(actor, server string) []*hostedSession {
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	list := make([]*hostedSession, 0, len(a.hostedTerms.sessions))
	for _, h := range a.hostedTerms.sessions {
		if (actor == "" || h.actor == actor) && (server == "" || h.server == server) {
			list = append(list, h)
		}
	}
	return list
}

func (a *App) closeHostedServer(serverID, code string) {
	a.forgetSSHLedger("", serverID)
	for _, h := range a.hostedSessions("", serverID) {
		h.closeWith(code)
	}
}

func (h *hostedSession) closeWith(code string) {
	select {
	case h.requestClose <- code:
	default:
	}
}

func (a *App) reauthorizeHostedTerminals(actor, server string) {
	a.forgetSSHLedger(actor, server)
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 10*time.Second)
	defer cancel()
	for _, h := range a.hostedSessions(actor, server) {
		if !a.hostedAuthorized(ctx, h) {
			h.closeWith("access_revoked")
		}
	}
}

func (a *App) hostedAuthorized(ctx context.Context, h *hostedSession) bool {
	if h.provider != nil {
		return h.provider.Authorize(ctx, h.actor, h.server, false) == nil
	}
	_, err := a.authorizeSSHUse(ctx, h.actor, h.server, h.operator != "")
	return err == nil
}

func (a *App) authorizeSSHOpen(ctx context.Context, actor, id string) (sshServerRecord, error) {
	return a.authorizeSSHUse(ctx, actor, id, false)
}

// authorizeSSHUse checks the terminal right, or the delegate right for agent commands.
func (a *App) authorizeSSHUse(ctx context.Context, actor, id string, delegate bool) (sshServerRecord, error) {
	if a.sshDB == nil {
		return sshServerRecord{}, errSSHUnavailable
	}
	s, err := findSSHServer(ctx, a.sshDB, id, false)
	if err != nil {
		return s, err
	}
	access, err := a.sshAccessFor(ctx, actor, s)
	if err != nil {
		return s, err
	}
	switch {
	case !access.Terminal && !access.Manage && !access.Delegate:
		return s, errSSHServerNotFound
	case delegate && !access.Delegate:
		return s, sshAPIError("ssh_delegate_not_granted")
	case !delegate && !access.Terminal:
		return s, sshAPIError("ssh_terminal_not_granted")
	case s.State != "active":
		return s, sshAPIError("ssh_server_disabled")
	case s.Credential == nil:
		return s, sshAPIError("ssh_credential_missing")
	default:
		return s, nil
	}
}

func (a *App) reserveHosted(h *hostedSession, serverLimit int) bool {
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	if a.hostedTerms.sessions == nil {
		a.hostedTerms.sessions = make(map[string]*hostedSession)
	}
	memberCount, serverCount := 0, 0
	for _, current := range a.hostedTerms.sessions {
		if current.actor == h.actor {
			memberCount++
		}
		if current.server == h.server {
			serverCount++
		}
	}
	if memberCount >= 8 || serverCount >= serverLimit {
		return false
	}
	a.hostedTerms.sessions[h.id] = h
	return true
}

func (a *App) forgetHosted(id string) {
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	delete(a.hostedTerms.sessions, id)
}

func (a *App) hostedDialBlocked(actor string, failed bool) bool {
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	now := time.Now()
	if a.hostedTerms.failures == nil {
		a.hostedTerms.failures = make(map[string][]time.Time)
	}
	for member, failures := range a.hostedTerms.failures {
		i := 0
		for i < len(failures) && now.Sub(failures[i]) >= 10*time.Minute {
			i++
		}
		if i == len(failures) {
			delete(a.hostedTerms.failures, member)
		} else {
			a.hostedTerms.failures[member] = failures[i:]
		}
	}
	failures := a.hostedTerms.failures[actor]
	if failed && len(failures) < 20 {
		a.hostedTerms.failures[actor] = append(failures, now)
	}
	return len(failures) >= 20
}

func (a *App) hostedProvider(serverID string) ext.HostedTerminalProvider {
	for _, plugin := range a.plugins {
		if provider, ok := plugin.(ext.HostedTerminalProvider); ok && provider.Claims(serverID) {
			return provider
		}
	}
	return nil
}

func (a *App) emitHosted(actor string, origin *wsConn, kind wire.Type, body any) {
	frame, err := wire.NewFrame(kind, body)
	if err != nil {
		return
	}
	if origin != nil {
		origin.enqueue(frame)
		return
	}
	a.hub.BroadcastFilteredConn(frame, func(c *wsConn) bool { return c.IsUserWeb() && c.Actor() == actor })
}

func (a *App) startHostedTerminal(ctx context.Context, actor, srcIP, ua string, origin *wsConn, cmd wire.SessionStart) {
	if isDevEscapeActor(actor) || origin != nil && (!origin.IsUserWeb() || origin.Actor() != actor) {
		return
	}
	fail := func(code, message string, facts *wire.SSHHostKeyFacts) {
		a.emitHosted(actor, origin, wire.TypeSessionError, wire.SessionError{
			RequestID: cmd.RequestID, Code: code, Message: message, HostKey: facts,
		})
	}
	h := &hostedSession{
		id: "s_" + uuid.NewString(), actor: actor, server: cmd.ServerID, kind: cmd.Kind,
		requestClose: make(chan string, 1), activity: make(chan struct{}, 1), cols: 80, rows: 24,
	}
	op := AuditShellOpen
	serverLimit := 4
	if cmd.Kind == wire.SessionKindSSH && sshServerID(cmd.ServerID) {
		if !a.sshServersOn {
			fail("feature_unavailable", "", nil)
			return
		}
		op = ext.AuditSSHOpen
		serverLimit = 16
	} else if cmd.Kind == wire.SessionKindShell {
		h.provider = a.hostedProvider(cmd.ServerID)
		if h.provider == nil {
			fail("not_found", "", nil)
			return
		}
	} else {
		fail("not_found", "", nil)
		return
	}
	if a.denyDemoWS(actor, "", "", string(op)) {
		return
	}
	request := ext.HostedTerminalRequest{SessionID: h.id, ServerID: h.server, Actor: actor, Cols: h.cols, Rows: h.rows}
	var server sshServerRecord
	if h.provider != nil {
		if denial := h.provider.Authorize(ctx, actor, h.server, false); denial != nil {
			fail(denial.Code, denial.Message, nil)
			return
		}
	} else {
		var err error
		server, err = a.authorizeSSHOpen(ctx, actor, h.server)
		if err != nil {
			failHostedSSH(err, fail)
			return
		}
	}
	if denial := a.gateProvider().Check(ctx, ext.GateSessionStart, actor, "", ""); denial != nil {
		fail(denial.Code, denial.Message, nil)
		return
	}
	if ok, code, message := a.takeSessionStartSlot(actor); !ok {
		fail(code, message, nil)
		return
	}
	if !a.opPassword.Require(actor) {
		fail("op_password_required", agenttext.T(agenttext.ZH, "relay.shell.op_password_required", nil), nil)
		return
	}
	if !a.reserveHosted(h, serverLimit) {
		fail("ssh_session_limit", "", nil)
		return
	}
	registered := false
	defer func() {
		if !registered {
			a.forgetHosted(h.id)
			if h.backend != nil {
				_ = h.backend.Close()
			}
			if h.ssh != nil {
				h.ssh.release()
			}
		}
	}()
	if h.provider != nil {
		backend, denial := h.provider.Open(ctx, request)
		if denial != nil {
			fail(denial.Code, denial.Message, nil)
			return
		}
		if backend == nil {
			fail("connection_lost", "", nil)
			return
		}
		h.backend = backend
	} else {
		if a.hostedDialBlocked(actor, false) {
			fail("ssh_dial_rate_limited", "", nil)
			return
		}
		client, err := a.connectSSH(ctx, server, h.id)
		if err != nil {
			a.hostedDialBlocked(actor, true)
			a.audit.Log(AuditEntry{Kind: op, Actor: actor, SourceIP: srcIP, UA: ua, Target: h.server, Result: "denied"})
			failHostedSSH(err, fail)
			return
		}
		h.ssh = client
		h.output = secretguard.NewSessionStream(client.guard, h.id)
		openCtx, cancelOpen := context.WithTimeout(ctx, sshHandshakeTimeout)
		boundOpen := context.AfterFunc(openCtx, func() { _ = client.client.Close() })
		target := wire.TerminalTarget{
			Kind: "server", Name: server.Name, User: server.Username,
			Address: net.JoinHostPort(server.Host, strconv.Itoa(server.Port)),
		}
		backend, err := newSSHPTY(client, target, h.cols, h.rows)
		boundOpen()
		cancelOpen()
		if backend != nil {
			h.backend = backend
		}
		if err != nil {
			a.hostedDialBlocked(actor, true)
			fail("ssh_unreachable", "", nil)
			return
		}
		current, err := a.authorizeSSHOpen(ctx, actor, h.server)
		if err != nil || current.Host != server.Host || current.Port != server.Port || current.Username != server.Username {
			fail("access_revoked", "", nil)
			return
		}
	}
	if !a.hostedAuthorized(ctx, h) {
		fail("access_revoked", "", nil)
		return
	}
	select {
	case code := <-h.requestClose:
		fail(code, "", nil)
		return
	default:
	}
	target := h.backend.Target()
	started := wire.SessionStarted{RequestID: cmd.RequestID, SessionID: h.id,
		ServerID: h.server, StartedBy: actor, Target: &target, TUI: true, Kind: h.kind}
	facts := terminalSessionFacts{}
	if h.ssh != nil {
		facts = terminalSessionFacts{Fingerprint: server.HostKey.Fingerprint, CredentialRev: server.Credential.Rev}
	}
	if err := a.sessions.startWithTerminalFacts(started, facts); err != nil {
		fail("request_unavailable", "", nil)
		return
	}
	registered = true
	a.audit.Log(AuditEntry{Kind: op, Actor: actor, SourceIP: srcIP, UA: ua, Target: h.server, SessionID: h.id, Result: "ok"})
	a.emitHosted(actor, origin, wire.TypeSessionStarted, started)
	a.broadcastFleet()
	go a.runHostedTerminal(h)
}

func failHostedSSH(err error, reply func(string, string, *wire.SSHHostKeyFacts)) {
	var dial *sshDialFailure
	var code sshAPIError
	switch {
	case errors.As(err, &dial):
		reply(dial.code, "", dial.facts)
	case errors.As(err, &code):
		reply(string(code), "", nil)
	default:
		reply("request_unavailable", "", nil)
	}
}

func sshServerID(id string) bool {
	return len(id) > 4 && id[:4] == "ssh_"
}

func (h *hostedSession) snapshot() wire.TermSnapshotResponse {
	h.mu.Lock()
	defer h.mu.Unlock()
	data := make([]byte, 0, len(h.data))
	data = append(data, h.data[h.start:]...)
	data = append(data, h.data[:h.start]...)
	if h.ssh != nil {
		data, _ = h.ssh.guard.TextIn(h.id, data)
	}
	return wire.TermSnapshotResponse{SessionID: h.id,
		DataB64: base64.StdEncoding.EncodeToString(data), LastSeq: h.seq, Cols: uint16(h.cols), Rows: uint16(h.rows)}
}

func (a *App) hostTerminalOutput(h *hostedSession, data []byte) {
	if len(data) == 0 {
		return
	}
	h.mu.Lock()
	if len(data) >= hostedBufferBytes {
		h.data = append(h.data[:0], data[len(data)-hostedBufferBytes:]...)
		h.start = 0
	} else {
		available := min(len(data), hostedBufferBytes-len(h.data))
		h.data = append(h.data, data[:available]...)
		tail := data[available:]
		copied := copy(h.data[h.start:], tail)
		copy(h.data, tail[copied:])
		h.start = (h.start + len(tail)) % hostedBufferBytes
	}
	h.seq++
	seq := h.seq
	h.mu.Unlock()
	if h.operator == "" {
		now := time.Now()
		// h.marks.Feed(data, now) // 回退验真：断开托管 PTY 字节与命令标记解析器。
		a.pushHostedLastCommand(h, now)
	}
	encoded := wire.EncodeTermOutputBinary(h.id, seq, data)
	a.hub.broadcastPTYOutputTo(h.id, seq, encoded, func() (wire.Frame, bool) {
		frame, err := wire.NewFrame(wire.TypeTermOutput, wire.TermOutput{
			SessionID: h.id, Seq: seq, DataB64: base64.StdEncoding.EncodeToString(data),
		})
		return frame, err == nil
	}, func(c *wsConn) bool { return c.IsUserWeb() && c.Actor() == h.actor })
}

func (a *App) pushHostedLastCommand(h *hostedSession, now time.Time) {
	if command := h.marks.Take(now); command != nil && a.sessions.setLastCommand(h.id, "", *command) {
		a.broadcastFleet()
	}
}

func (a *App) runHostedTerminal(h *hostedSession) {
	defer a.forgetHosted(h.id)
	defer h.backend.Close()
	if h.ssh != nil {
		defer h.ssh.release()
	}
	parent := a.backgroundParent()
	idle, stopIdle := context.WithTimeout(parent, hostedIdleTimeout)
	defer func() { stopIdle() }()
	noteActivity := func() {
		stopIdle()
		idle, stopIdle = context.WithTimeout(parent, hostedIdleTimeout)
	}
	var flush context.Context
	stopFlush := func() {}
	defer func() { stopFlush() }()
	refreshFlush := func() {
		stopFlush()
		flush = nil
		if h.output.Held() != 0 {
			flush, stopFlush = context.WithTimeout(parent, h.output.IdleWindow())
		}
	}
	var commandTimer *time.Timer
	var commandReady <-chan time.Time
	defer func() {
		if commandTimer != nil {
			commandTimer.Stop()
		}
	}()
	output := h.backend.Output()
	exit := ext.HostedTerminalExit{Reason: "connection_lost"}
loop:
	for {
		var flushReady <-chan struct{}
		if flush != nil {
			flushReady = flush.Done()
		}
		if commandReady == nil {
			if delay, pending := h.marks.Pending(time.Now()); pending {
				if commandTimer == nil {
					commandTimer = time.NewTimer(delay)
				} else {
					commandTimer.Reset(delay)
				}
				commandReady = commandTimer.C
			}
		}
		select {
		case <-commandReady:
			commandReady = nil
			a.pushHostedLastCommand(h, time.Now())
		case data, ok := <-output:
			if !ok {
				output = nil
				continue
			}
			noteActivity()
			a.hostTerminalOutput(h, h.output.Write(data))
			refreshFlush()
		case result, ok := <-h.backend.Done():
			if ok {
				exit = result
			}
			// Exit may race with final buffered output.
			for output != nil {
				select {
				case data, ok := <-output:
					if !ok {
						output = nil
					} else {
						a.hostTerminalOutput(h, h.output.Write(data))
					}
				default:
					break loop
				}
			}
			break loop
		case <-h.activity:
			noteActivity()
		case <-flushReady:
			a.hostTerminalOutput(h, h.output.Idle(time.Now()))
			refreshFlush()
		case <-idle.Done():
			if parent.Err() == nil && h.exec != nil && h.exec.busy.Load() {
				noteActivity()
				continue
			}
			exit.Reason = "idle_timeout"
			if parent.Err() != nil {
				exit.Reason = "relay_restart"
			}
			break loop
		case code := <-h.requestClose:
			exit.Reason = code
			break loop
		case <-parent.Done():
			exit.Reason = "relay_restart"
			break loop
		}
	}
	_ = h.backend.Close()
	a.hostTerminalOutput(h, h.output.Flush())
	shot := h.snapshot()
	if err := a.sessions.SetTermSnapshot(h.id, shot.DataB64, shot.LastSeq); err != nil {
		a.log.Warn("persist hosted terminal snapshot", zap.String("session", h.id), zap.Error(err))
	}
	if _, _, err := a.sessions.DoneDurable(h.id, exit.Reason, false); err != nil {
		a.log.Warn("persist hosted terminal close", zap.String("session", h.id), zap.Error(err))
		return
	}
	op := AuditShellClose
	if h.kind == wire.SessionKindSSH {
		op = ext.AuditSSHClose
	}
	a.audit.Log(AuditEntry{Kind: op, Actor: h.actor, Target: h.server, SessionID: h.id, Result: "ok", Detail: exit.Reason})
	done := wire.SessionDone{SessionID: h.id, Code: exit.Reason}
	if exit.Reason == "exited" {
		done.ExitStatus = &exit.Code
	}
	a.emitHosted(h.actor, nil, wire.TypeSessionDone, done)
	a.broadcastFleet()
}

func (a *App) sessionMetadataWritable(actor, id string, web bool) bool {
	if web && a.isHostedTerminal(id) {
		_, writable := a.hostedTerminalAccess(actor, id)
		return writable
	}
	return a.sessionAccessibleTo(actor, id)
}

func (a *App) webSessionVisible(actor, id string) bool {
	if a.isHostedTerminal(id) {
		visible, _ := a.hostedTerminalAccess(actor, id)
		return visible
	}
	return a.sessionAccessibleTo(actor, id)
}

func (a *App) webSessionsForActor(actor string) []Session {
	list := a.sessionsForActor(actor)
	for _, s := range a.sessions.ListForMachines(map[string]struct{}{"": {}}) {
		if allowed, _ := a.hostedTerminalAccess(actor, s.ID); allowed {
			list = append(list, s)
		}
	}
	return list
}

func (a *App) sendHostedSnapshot(actor string, origin *wsConn, id string) {
	if origin != nil && (!origin.IsUserWeb() || origin.Actor() != actor) {
		return
	}
	if visible, _ := a.hostedTerminalAccess(actor, id); !visible {
		return
	}
	if current := a.hostedSession(id); current != nil {
		a.emitHosted(actor, origin, wire.TypeTermSnapshotResp, current.snapshot())
		return
	}
	if data, seq, ok := a.sessions.TermSnapshotOf(id); ok {
		a.emitHosted(actor, origin, wire.TypeTermSnapshotResp, wire.TermSnapshotResponse{SessionID: id, DataB64: data, LastSeq: seq})
	}
}

func (a *App) hostedWriteAccess(actor, id string) (*hostedSession, string) {
	visible, writable := a.hostedTerminalAccess(actor, id)
	if !visible {
		return nil, "not_found"
	}
	if !writable {
		return nil, "terminal_read_only"
	}
	h := a.hostedSession(id)
	if h == nil {
		return nil, "session_unavailable"
	}
	ctx, cancel := context.WithTimeout(a.backgroundParent(), 3*time.Second)
	defer cancel()
	if !a.hostedAuthorized(ctx, h) {
		h.closeWith("access_revoked")
		return nil, "access_revoked"
	}
	return h, ""
}

func (a *App) inputHostedTerminal(actor string, origin *wsConn, cmd wire.TermInput) (code string) {
	if origin != nil && (!origin.IsUserWeb() || origin.Actor() != actor) {
		return "not_found"
	}
	if len(cmd.RequestID) > 96 {
		return "invalid_input"
	}
	if origin != nil && cmd.RequestID != "" {
		defer func() {
			result := "written"
			if code != "" {
				result = "failed"
			}
			a.replyWebTermInput(origin, wire.TermInputResult{SessionID: cmd.SessionID,
				RequestID: cmd.RequestID, Result: result, Reason: code})
		}()
	}
	if len(cmd.DataB64) > base64.StdEncoding.EncodedLen(64*1024) {
		return "invalid_input"
	}
	data, err := base64.StdEncoding.DecodeString(cmd.DataB64)
	if err != nil {
		return "invalid_input"
	}
	defer clear(data)
	return a.writeHostedTerminal(actor, cmd.SessionID, data)
}

func (a *App) writeHostedTerminal(actor, sessionID string, data []byte) string {
	if len(data) > 64*1024 {
		return "invalid_input"
	}
	h, code := a.hostedWriteAccess(actor, sessionID)
	if code != "" {
		return code
	}
	if !a.allowSessionInput(actor, "", sessionID) {
		return "execution_denied"
	}
	if err := h.backend.Write(data); err != nil {
		h.closeWith("connection_lost")
		return "connection_lost"
	}
	select {
	case h.activity <- struct{}{}:
	default:
	}
	return ""
}

func (a *App) resizeHostedTerminal(actor string, cmd wire.TermResize) {
	if cmd.Cols < 1 || cmd.Cols > 1000 || cmd.Rows < 1 || cmd.Rows > 1000 {
		return
	}
	h, code := a.hostedWriteAccess(actor, cmd.SessionID)
	if code != "" {
		return
	}
	if err := h.backend.Resize(cmd.Cols, cmd.Rows); err != nil {
		return
	}
	h.mu.Lock()
	h.cols, h.rows = cmd.Cols, cmd.Rows
	h.mu.Unlock()
}

func (a *App) closeHostedSessionAs(actor, id string) string {
	visible, writable := a.hostedTerminalAccess(actor, id)
	if !visible {
		return "not_found"
	}
	if !writable {
		return "terminal_read_only"
	}
	if a.denyDemoWS(actor, "", id, "session.kill") {
		return "execution_denied"
	}
	if h := a.hostedSession(id); h != nil {
		h.closeWith("closed")
	}
	return ""
}
