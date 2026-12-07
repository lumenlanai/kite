package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/google/uuid"
	"golang.org/x/crypto/ssh"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/wire"
)

const (
	sshExecTailBytes = 64 * 1024
	sshRunRecordTTL  = 10 * time.Minute
)

type sshRunArguments struct {
	Server         string `json:"server"`
	Command        string `json:"command"`
	SessionRef     string `json:"sessionRef,omitempty"`
	TimeoutSec     int64  `json:"timeoutSec,omitempty"`
	IdempotencyKey string `json:"idempotencyKey,omitempty"`
	DecisionID     string `json:"decisionId,omitempty"`
}

type sshRunResult struct {
	SessionRef string `json:"sessionRef"`
	ServerID   string `json:"serverId"`
	ServerName string `json:"serverName"`
	RemoteUser string `json:"remoteUser"`
	ExitStatus int    `json:"exitStatus"`
	Stdout     string `json:"stdout"`
	Stderr     string `json:"stderr"`
	Truncated  bool   `json:"truncated"`
	DurationMs int64  `json:"durationMs"`
}

// sshRunRecord is the in-memory idempotency record of one delegated command (3.4).
type sshRunRecord struct {
	sessionRef string
	result     any
	err        error
	finished   time.Time
}

// sshOperatorOf names the agent that delegates commands: its session, or its remote credential.
func sshOperatorOf(c agentCredential) string {
	if sid := callerSessionOf(c); sid != "" {
		return sid
	}
	return c.ID
}

func (a *App) runSSHCommand(ctx context.Context, caller agentCredential, raw json.RawMessage) (any, error) {
	var args sshRunArguments
	if jsonx.DecodeStrict(raw, &args) != nil || strings.TrimSpace(args.Command) == "" || len(args.Command) > 16*1024 ||
		strings.ContainsRune(args.Command, 0) || len(args.IdempotencyKey) > 128 || args.TimeoutSec < 0 {
		return nil, errSSHInvalid
	}
	timeout := wire.RemoteShellTimeout(min(args.TimeoutSec, 3600) * 1000)
	runKey := ""
	if args.IdempotencyKey != "" {
		runKey = caller.Owner + "\x00" + args.IdempotencyKey
		if replay, ok := a.sshRunReplay(runKey); ok {
			return replay()
		}
	}
	s, ambiguous, err := a.resolveSSHServer(ctx, caller.Owner, strings.TrimSpace(args.Server))
	if err != nil || ambiguous != nil {
		return ambiguous, err
	}
	if s, err = a.authorizeSSHUse(ctx, caller.Owner, s.ServerID, true); err != nil {
		return nil, err
	}
	if pending, err := a.approveSSHCommand(ctx, caller, s, args.Command, strings.TrimSpace(args.DecisionID)); pending != nil || err != nil {
		return pending, err
	}
	h, err := a.delegatedSSHSession(ctx, caller, s, args.SessionRef)
	if err != nil {
		return nil, err
	}
	var record *sshRunRecord
	if runKey != "" {
		var replay func() (any, error)
		if record, replay = a.sshRunBegin(runKey, h.id); replay != nil {
			return replay()
		}
	}
	result, err := a.execSSHCommand(ctx, h, s, args.Command, timeout)
	var out any
	if err == nil {
		out = result
	}
	if record != nil {
		a.sshRunFinish(record, out, err)
	}
	return out, err
}

// sshRunReplay answers a retried idempotency key: still running, or the result kept for 10 minutes.
func (a *App) sshRunReplay(key string) (func() (any, error), bool) {
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	now := time.Now()
	for k, r := range a.hostedTerms.runs {
		if !r.finished.IsZero() && now.Sub(r.finished) >= sshRunRecordTTL {
			delete(a.hostedTerms.runs, k)
		}
	}
	r, ok := a.hostedTerms.runs[key]
	if !ok {
		return nil, false
	}
	if r.finished.IsZero() {
		ref := r.sessionRef
		return func() (any, error) { return map[string]any{"error": "ssh_command_running", "sessionRef": ref}, nil }, true
	}
	return func() (any, error) { return r.result, r.err }, true
}

func (a *App) sshRunBegin(key, sessionRef string) (*sshRunRecord, func() (any, error)) {
	if replay, ok := a.sshRunReplay(key); ok {
		return nil, replay
	}
	a.hostedTerms.mu.Lock()
	defer a.hostedTerms.mu.Unlock()
	if a.hostedTerms.runs == nil {
		a.hostedTerms.runs = make(map[string]*sshRunRecord)
	}
	if _, raced := a.hostedTerms.runs[key]; raced {
		return nil, func() (any, error) {
			return map[string]any{"error": "ssh_command_running", "sessionRef": sessionRef}, nil
		}
	}
	r := &sshRunRecord{sessionRef: sessionRef}
	a.hostedTerms.runs[key] = r
	return r, nil
}

func (a *App) sshRunFinish(r *sshRunRecord, result any, err error) {
	a.hostedTerms.mu.Lock()
	r.result, r.err, r.finished = result, err, time.Now()
	a.hostedTerms.mu.Unlock()
}

// delegatedSSHSession reuses the caller's live delegated session on this server, or opens one.
// The session row is read-only for the initiating member and invisible to everyone else.
func (a *App) delegatedSSHSession(ctx context.Context, caller agentCredential, s sshServerRecord, ref string) (*hostedSession, error) {
	operator := sshOperatorOf(caller)
	if h := a.hostedSession(strings.TrimSpace(ref)); h != nil && h.exec != nil &&
		h.actor == caller.Owner && h.operator == operator && h.server == s.ServerID {
		return h, nil
	}
	h := &hostedSession{
		id: "s_" + uuid.NewString(), actor: caller.Owner, server: s.ServerID, kind: wire.SessionKindSSH, operator: operator,
		requestClose: make(chan string, 1), activity: make(chan struct{}, 1), cols: 80, rows: 24,
	}
	if a.hostedDialBlocked(h.actor, false) {
		return nil, sshAPIError("ssh_dial_rate_limited")
	}
	if !a.reserveHosted(h, 16) {
		return nil, sshAPIError("ssh_session_limit")
	}
	registered := false
	defer func() {
		if !registered {
			a.forgetHosted(h.id)
			if h.ssh != nil {
				h.ssh.release()
			}
		}
	}()
	conn, err := a.connectSSH(ctx, s, h.id)
	if err != nil {
		a.hostedDialBlocked(h.actor, true)
		a.audit.Log(AuditEntry{Kind: ext.AuditSSHOpen, Actor: h.actor, Target: h.server, Result: "denied", Detail: err.Error()})
		return nil, err
	}
	h.ssh = conn
	h.output = secretguard.NewSessionStream(conn.guard, h.id)
	h.exec = newSSHExecTerminal(conn, wire.TerminalTarget{Kind: "server", Name: s.Name, User: s.Username})
	h.backend = h.exec
	target := h.exec.Target()
	started := wire.SessionStarted{SessionID: h.id, ServerID: h.server, StartedBy: h.actor,
		Target: &target, TUI: true, Kind: h.kind, Operator: operator}
	if err := a.sessions.startWithTerminalFacts(started, terminalSessionFacts{
		Fingerprint: s.HostKey.Fingerprint, CredentialRev: s.Credential.Rev,
	}); err != nil {
		return nil, errors.New("request_unavailable")
	}
	registered = true
	a.audit.Log(AuditEntry{Kind: ext.AuditSSHOpen, Actor: h.actor, Target: h.server, SessionID: h.id, Result: "ok", Detail: "delegate " + operator})
	a.emitHosted(h.actor, nil, wire.TypeSessionStarted, started)
	a.broadcastFleet()
	go a.runHostedTerminal(h)
	return h, nil
}

// execSSHCommand runs one command on its own exec channel. The screen shows "$ command",
// the output and the exit line; the returned tails are redacted first, then truncated.
func (a *App) execSSHCommand(ctx context.Context, h *hostedSession, s sshServerRecord, command string, timeout time.Duration) (sshRunResult, error) {
	x := h.exec
	x.mu.Lock()
	defer x.mu.Unlock()
	x.busy.Store(true) // a long silent command does not end the session as idle
	defer x.busy.Store(false)
	session, err := x.conn.client.NewSession()
	if err != nil {
		h.closeWith("connection_lost")
		return sshRunResult{}, &sshDialFailure{code: "ssh_unreachable"}
	}
	defer session.Close()
	stdout, stderr := &sshExecTail{x: x, stream: secretguard.NewSessionStream(x.conn.guard, h.id)},
		&sshExecTail{x: x, stream: secretguard.NewSessionStream(x.conn.guard, h.id)}
	session.Stdout, session.Stderr = stdout, stderr
	x.emit([]byte("$ " + command + "\r\n"))
	h.touch()
	began := time.Now()
	if err := session.Start(command); err != nil {
		h.closeWith("connection_lost")
		return sshRunResult{}, &sshDialFailure{code: "ssh_unreachable"}
	}
	wait := make(chan error, 1)
	go func() { wait <- session.Wait() }()
	deadline := time.NewTimer(timeout)
	defer deadline.Stop()
	var waitErr error
	for finished := false; !finished; {
		select {
		case waitErr = <-wait:
			finished = true
		case <-deadline.C:
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
			waitErr, finished = <-wait, true
		case <-ctx.Done():
			_ = session.Signal(ssh.SIGKILL)
			_ = session.Close()
			waitErr, finished = <-wait, true
		}
	}
	exit := 0
	var exitErr *ssh.ExitError
	if errors.As(waitErr, &exitErr) {
		exit = exitErr.ExitStatus()
	} else if waitErr != nil {
		exit = -1
	}
	x.emit([]byte(agenttext.T(agenttext.ZH, "sshsrv.exec.exit", agenttext.P{"code": exit}) + "\r\n"))
	h.touch()
	stdout.close()
	stderr.close()
	result := sshRunResult{SessionRef: h.id, ServerID: s.ServerID, ServerName: s.Name, RemoteUser: s.Username,
		ExitStatus: exit, Stdout: stdout.text(), Stderr: stderr.text(), Truncated: stdout.cut || stderr.cut,
		DurationMs: time.Since(began).Milliseconds()}
	detail, _ := json.Marshal(map[string]any{"command": textx.TruncRunes(command, 2000), "exitStatus": exit,
		"bytes": stdout.total + stderr.total, "operator": h.operator})
	a.audit.Log(AuditEntry{Kind: ext.AuditSSHExec, Actor: h.actor, Target: h.server, SessionID: h.id, Result: "ok", Detail: string(detail)})
	return result, nil
}

// sshExecTail keeps the redacted tail of one output stream and mirrors the raw bytes to the screen,
// where the session stream redacts them again before anything is buffered or sent.
type sshExecTail struct {
	x      *sshExecTerminal
	stream *secretguard.Stream
	data   []byte
	total  int
	cut    bool
}

func (t *sshExecTail) Write(p []byte) (int, error) {
	t.total += len(p)
	t.x.emit(append([]byte(nil), p...))
	t.keep(t.stream.Write(p))
	return len(p), nil
}

func (t *sshExecTail) keep(p []byte) {
	t.data = append(t.data, p...)
	if over := len(t.data) - sshExecTailBytes; over > 0 {
		t.data, t.cut = append(t.data[:0], t.data[over:]...), true
	}
}

func (t *sshExecTail) close() { t.keep(t.stream.Flush()) }

func (t *sshExecTail) text() string { return strings.ToValidUTF8(string(t.data), "�") }

// sshExecTerminal is the read-only backend of a delegated session: no input, one exec channel per command.
type sshExecTerminal struct {
	mu     sync.Mutex
	busy   atomic.Bool
	conn   *sshOpenConnection
	target wire.TerminalTarget
	output chan []byte
	done   chan ext.HostedTerminalExit
	closed chan struct{}
	once   sync.Once
}

func newSSHExecTerminal(conn *sshOpenConnection, target wire.TerminalTarget) *sshExecTerminal {
	t := &sshExecTerminal{conn: conn, target: target, output: make(chan []byte, 64),
		done: make(chan ext.HostedTerminalExit, 1), closed: make(chan struct{})}
	go func() {
		_ = conn.client.Wait()
		t.done <- ext.HostedTerminalExit{Reason: "connection_lost"}
	}()
	return t
}

func (t *sshExecTerminal) emit(p []byte) {
	select {
	case t.output <- p:
	case <-t.closed:
	}
}

func (t *sshExecTerminal) Target() wire.TerminalTarget         { return t.target }
func (t *sshExecTerminal) Output() <-chan []byte               { return t.output }
func (t *sshExecTerminal) Done() <-chan ext.HostedTerminalExit { return t.done }
func (t *sshExecTerminal) Resize(int, int) error               { return nil }
func (t *sshExecTerminal) Write([]byte) error                  { return errors.New("terminal_read_only") }
func (t *sshExecTerminal) Close() error {
	t.once.Do(func() {
		close(t.closed)
		_ = t.conn.client.Close()
	})
	return nil
}

func (h *hostedSession) touch() {
	select {
	case h.activity <- struct{}{}:
	default:
	}
}
