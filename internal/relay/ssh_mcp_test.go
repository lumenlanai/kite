package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"net"
	"net/http"
	"net/netip"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"
	"go.uber.org/zap/zaptest/observer"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type sshFixtureDelegatedPolicy struct{ managementDelegatedPolicy }

func (p sshFixtureDelegatedPolicy) ToolScopeAllowed(id Identity, name string) bool {
	return sessiontools.IsSSHServerTool(name) || p.managementDelegatedPolicy.ToolScopeAllowed(id, name)
}

func TestSSHCredentialNeverReachesModelOrLogs(t *testing.T) {
	const password = "ssh-test-credential-redaction-461c5d8e"
	listener, attempts := newSSHFixture(t, password, nil)
	a, router, actor := sshFixtureApp(t, listener)
	obs, logs := observer.New(zap.DebugLevel)
	a.log = zap.New(obs)
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	caller := agentCredential{ID: "ssh-model-test", Owner: actor, Scopes: []string{"sessions.write", "machines.read"}, ExpiresAt: time.Now().Add(time.Hour)}
	if err := a.agentAuth.createCredential(ctx, caller); err != nil {
		t.Fatal(err)
	}
	add := json.RawMessage(`{"idempotencyKey":"redaction","name":"redaction fixture","host":"fixture.test","username":"operator","authMethod":"password"}`)
	preview, err := a.agentToolCall(ctx, caller, sessiontools.AddSSHServer, add)
	if err != nil {
		t.Fatal(err)
	}
	var page wire.SSHServerList
	sshFixtureRequest(t, router, http.MethodGet, wire.SSHServersPath, nil, http.StatusOK, &page)
	if len(page.Servers) != 0 {
		t.Fatal("preview created a server")
	}
	cardID, _ := decodeJournalResult(preview)["decisionId"].(string)
	if cardID == "" {
		t.Fatalf("add did not produce a card: %v", preview)
	}
	if _, _, err := a.finishDecision(ctx, actor, cardID, decisionAnswered, relayChoiceLabel("approval.approve"), decisionByUser, "web"); err != nil {
		t.Fatal(err)
	}
	confirmed, _ := a.approvalOf(cardID)
	if confirmed.Outcome == nil || confirmed.Outcome.Status != "applied" {
		t.Fatalf("add outcome: %+v", confirmed.Outcome)
	}
	if again, err := a.agentToolCall(ctx, caller, sessiontools.AddSSHServer, add); err != nil || decodeJournalResult(again)["decisionId"] != cardID {
		t.Fatalf("repeated add was not the same card: %v %v", again, err)
	}
	sshFixtureRequest(t, router, http.MethodGet, wire.SSHServersPath, nil, http.StatusOK, &page)
	if len(page.Servers) != 1 {
		t.Fatal("confirmation duplicated the server")
	}
	s := page.Servers[0]
	path := wire.SSHServersPath + "/" + s.ServerID
	sshFixtureRequest(t, router, http.MethodPut, path+"/credential", wire.SSHServerCredentialRequest{
		AuthMethod: "password", Password: password, ExpectedVersion: s.Version,
	}, http.StatusOK, nil)
	web := fakeWebConn(actor, false)
	web.userWeb = true
	a.hub.addWeb(web)
	open := func() {
		t.Helper()
		a.handleWebCommandCtx(actor, "", "", web, mustFrame(t, wire.TypeSessionStart,
			wire.SessionStart{ServerID: s.ServerID, Kind: wire.SessionKindSSH, RequestID: "redaction-start"}))
	}
	open()
	var refused wire.SessionError
	sshFixtureFrame(t, web, wire.TypeSessionError, &refused)
	if refused.Code != "ssh_host_key_unverified" || refused.HostKey == nil || attempts.Load() != 0 {
		t.Fatal("unexpected first host verification")
	}
	serverArg, err := json.Marshal(map[string]string{"server": s.ServerID})
	if err != nil {
		t.Fatal(err)
	}
	request, err := a.agentToolCall(ctx, caller, sessiontools.TrustSSHHostKey, serverArg)
	if err != nil {
		t.Fatal(err)
	}
	trustID, _ := request.(map[string]any)["decisionId"].(string)
	card, found, err := a.decisions.GetDecision(ctx, actor, trustID)
	if err != nil || !found {
		t.Fatal("missing host identity decision")
	}
	if _, changed, err := a.finishDecision(ctx, actor, trustID, decisionAnswered, "trust", actor, "web"); err != nil || !changed {
		t.Fatalf("answer host key card: changed=%v err=%v", changed, err)
	}
	open()
	var started wire.SessionStarted
	sshFixtureFrame(t, web, wire.TypeSessionStarted, &started)
	var data wire.TermOutput
	sshFixtureFrame(t, web, wire.TypeTermOutput, &data)
	output, err := base64.StdEncoding.DecodeString(data.DataB64)
	if err != nil || bytes.Contains(output, []byte(password)) {
		t.Fatal("terminal output revealed credential")
	}
	shot := a.hostedSession(started.SessionID).snapshot()
	rawSnapshot, err := base64.StdEncoding.DecodeString(shot.DataB64)
	if err != nil || bytes.Contains(rawSnapshot, []byte(password)) {
		t.Fatal("live snapshot revealed credential")
	}
	a.closeHostedSessionAs(actor, started.SessionID)
	sshFixtureFrame(t, web, wire.TypeSessionDone, nil)
	final, _, _ := a.sessions.TermSnapshotOf(started.SessionID)
	rawFinal, err := base64.StdEncoding.DecodeString(final)
	if err != nil || bytes.Contains(rawFinal, []byte(password)) {
		t.Fatal("persisted snapshot revealed credential")
	}
	listed, err := a.agentToolCall(ctx, caller, sessiontools.ListSSHServers, json.RawMessage(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	link, err := a.agentToolCall(ctx, caller, sessiontools.RequestSSHCredential, serverArg)
	if err != nil {
		t.Fatal(err)
	}
	caller.Scopes = append(caller.Scopes, "remote.exec")
	leak := func(decision string) (any, error) {
		return a.agentToolCall(ctx, caller, sessiontools.RunSSHCommand, json.RawMessage(
			`{"server":"`+s.ServerID+`","command":"leak","decisionId":"`+decision+`"}`))
	}
	asked, err := leak("")
	leakCard, _ := asked.(map[string]any)["decisionId"].(string)
	if err != nil || leakCard == "" {
		t.Fatalf("delegated command skipped approval: %v", err)
	}
	if _, _, err := a.finishDecision(ctx, actor, leakCard, decisionAnswered, "allowOnce", actor, "web"); err != nil {
		t.Fatal(err)
	}
	ran, err := leak(leakCard)
	result, _ := ran.(sshRunResult)
	if err != nil || a.hostedSession(result.SessionRef) == nil {
		t.Fatalf("delegated command failed: %v", err)
	}
	delegated, _ := base64.StdEncoding.DecodeString(a.hostedSession(result.SessionRef).snapshot().DataB64)
	if len(result.Stdout) < 1024 || bytes.Contains([]byte(result.Stdout+result.Stderr), []byte(password[len(password)/2:])) ||
		bytes.Contains(delegated, []byte(password)) {
		t.Fatal("delegated output revealed credential")
	}
	for _, exported := range []any{listed, preview, confirmed, link, card, ran, a.audit.Query(AuditQuery{Actor: actor}), logs.All()} {
		p, err := json.Marshal(exported)
		if err != nil || bytes.Contains(p, []byte(password)) {
			t.Fatal("credential entered an MCP, audit or log result")
		}
	}
	second, secondAttempts := newSSHFixture(t, password, nil)
	ctxRetarget, cancelRetarget := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancelRetarget()
	stored, err := findSSHServer(ctxRetarget, a.sshDB, s.ServerID, false)
	if err != nil {
		t.Fatal(err)
	}
	newHost := "new-fixture.test"
	sshFixtureRequest(t, router, http.MethodPatch, path, wire.SSHServerUpdateRequest{
		ExpectedVersion: stored.Version, Host: &newHost,
	}, http.StatusOK, &s)
	if s.Credential != nil || s.HostKey.State != "unverified" || s.HostKey.Fingerprint != "" {
		t.Fatal("retarget kept credential or host identity")
	}
	a.sshResolveIP = func(context.Context, string, string) ([]netip.Addr, error) {
		return []netip.Addr{netip.MustParseAddr("192.168.56.13")}, nil
	}
	a.sshDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, second.Addr().String())
	}
	open()
	sshFixtureFrame(t, web, wire.TypeSessionError, &refused)
	if refused.Code != "ssh_credential_missing" || secondAttempts.Load() != 0 {
		t.Fatalf("retarget result=%s, authentication attempts=%d", refused.Code, secondAttempts.Load())
	}

	// C25 checks the relay policy and the static gate advertised to the daemon.
	useTestWebAuthn(a, managementWebIdentity{})
	a.delegatedPolicy = sshFixtureDelegatedPolicy{managementDelegatedPolicy: managementDelegatedPolicy{scopes: caller.Scopes}}
	mcpRouter := gin.New()
	a.RegisterRoutes(mcpRouter)
	list := func(token string) []sessiontools.Tool {
		return listedMCPTools(t, mcpRouter, func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+token) })
	}
	const machine, session = "m-ssh-capability", "s-ssh-capability"
	origin := seedOwnedMachine(a, "user-alice", machine, "")
	mcpCheck.NoError(t, a.sessions.Start(wire.SessionStarted{SessionID: session, MachineID: machine, StartedBy: "user-alice", Agent: "codex", TUI: true}))
	if a.contributedTools == nil {
		a.contributedTools = make(map[string]installedMCPTool)
	}
	for _, tool := range sessiontools.SSHServerTools() {
		a.contributedTools[tool.Name] = installedMCPTool{Tool: tool, ToolScope: ext.ToolScope{Conversation: true, AgentScope: "sessions.write"},
			call: func(context.Context, ext.ToolCall) (ext.ToolResult, error) {
				t.Error("a disabled SSH tool reached its handler")
				return nil, nil
			}}
	}
	a.sshServersOn = false
	unavailable := a.helloAckUnavailableTools()
	externalTools := append(list("alice"), list("delegated-alice")...)
	conversation := mcpTestCall(t, a, origin, session, wire.MethodConversationToolsList, nil)
	mcpCheck.Equal(t, wire.ActionToolStatusOK, conversation.Status, conversation.Message)
	for _, tool := range sessiontools.SSHServerTools() {
		if !slices.Contains(unavailable, tool.Name) ||
			a.agentToolPermittedWith(caller, tool.Name, true, func(string) bool { return true }) {
			t.Errorf("SSH off did not hide %s", tool.Name)
		}
		mcpCheck.False(t, slices.ContainsFunc(externalTools, func(item sessiontools.Tool) bool { return item.Name == tool.Name }))
		mcpCheck.NotContains(t, string(conversation.Data), tool.Name)
	}
	for _, name := range unavailable {
		if !sessiontools.RelayOptionalTool(name) {
			t.Errorf("daemon pre-ack policy omits optional tool %s", name)
		}
	}
	before := secondAttempts.Load()
	if _, err := leak(leakCard); err == nil || err.Error() != "unknown_tool" || secondAttempts.Load() != before {
		t.Fatalf("disabled SSH call returned %v with %d new attempts", err, secondAttempts.Load()-before)
	}
}

func TestDelegatedSSHCommandNeedsApprovalAndHostKey(t *testing.T) {
	const password = "delegate-fixture-password"
	listener, _ := newSSHFixture(t, password, nil)
	a, router, actor := sshFixtureApp(t, listener)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	var s wire.SSHServerView
	sshFixtureRequest(t, router, http.MethodPost, wire.SSHServersPath, wire.SSHServerCreateRequest{
		Scope: wire.SSHServerScope{Kind: "personal"}, IdempotencyKey: "delegate",
		Name: "delegate fixture", Host: "fixture.test", Port: 22, Username: "operator", AuthMethod: "password",
	}, http.StatusOK, &s)
	path := wire.SSHServersPath + "/" + s.ServerID
	sshFixtureRequest(t, router, http.MethodPut, path+"/credential", wire.SSHServerCredentialRequest{
		AuthMethod: "password", Password: password, ExpectedVersion: s.Version,
	}, http.StatusOK, nil)
	web := fakeWebConn(actor, false)
	web.userWeb = true
	a.hub.addWeb(web)
	a.handleWebCommandCtx(actor, "", "", web, mustFrame(t, wire.TypeSessionStart,
		wire.SessionStart{ServerID: s.ServerID, Kind: wire.SessionKindSSH, RequestID: "identity"}))
	var refused wire.SessionError
	sshFixtureFrame(t, web, wire.TypeSessionError, &refused)
	sshFixtureRequest(t, router, http.MethodPost, path+"/host-key", wire.SSHServerHostKeyRequest{
		ExpectedVersion: s.Version + 1, Algorithm: refused.HostKey.Algorithm, Fingerprint: refused.HostKey.Fingerprint,
	}, http.StatusOK, &s)

	agentA := agentCredential{ID: "agent-a", Owner: actor, Scopes: []string{"machines.read", "remote.exec"}}
	agentB := agentA
	agentB.ID = "agent-b"
	run := func(c agentCredential, args map[string]any) (map[string]any, string) {
		t.Helper()
		args["server"] = s.ServerID
		raw, _ := json.Marshal(args)
		out, err := a.agentToolCall(ctx, c, sessiontools.RunSSHCommand, raw)
		if err != nil {
			return nil, err.Error()
		}
		var m map[string]any
		p, _ := json.Marshal(out)
		_ = json.Unmarshal(p, &m)
		code, _ := m["error"].(string)
		return m, code
	}
	answer := func(id, choice string) {
		t.Helper()
		if _, _, err := a.finishDecision(ctx, actor, id, decisionAnswered, choice, actor, "web"); err != nil {
			t.Fatalf("answer %s: %v", choice, err)
		}
	}
	m, code := run(agentA, map[string]any{"command": "hostname"})
	first, _ := m["decisionId"].(string)
	if code != "approval_required" || first == "" {
		t.Fatalf("first command did not ask the member: %s", code)
	}
	if n := decisionNotices(t, a, actor, first); n != 1 {
		t.Fatalf("first command card sent %d notices", n)
	}
	if _, code = run(agentA, map[string]any{"command": "hostname", "decisionId": first}); code != "approval_required" {
		t.Fatalf("unanswered card ran the command: %s", code)
	}
	answer(first, "allowOnce")
	if _, code = run(agentA, map[string]any{"command": "whoami", "decisionId": first}); code != "approval_mismatch" {
		t.Fatalf("approval covered another command: %s", code)
	}
	if _, code = run(agentB, map[string]any{"command": "hostname", "decisionId": first}); code != "approval_mismatch" {
		t.Fatalf("approval covered another agent: %s", code)
	}
	m, code = run(agentA, map[string]any{"command": "hostname", "decisionId": first})
	ref, _ := m["sessionRef"].(string)
	if code != "" || m["stdout"] != "ran:hostname\n" || m["exitStatus"] != float64(3) || m["remoteUser"] != "operator" || ref == "" {
		t.Fatalf("approved command result: %v %s", m, code)
	}
	if sess, ok := a.sessions.Get(ref); !ok || sess.Operator != "agent-a" || sess.ServerID != s.ServerID || sess.StartedBy != actor {
		t.Fatalf("delegated session row: %+v", sess)
	}
	if visible, writable := a.hostedTerminalAccess(actor, ref); !visible || writable {
		t.Fatal("member must watch the delegated terminal read-only")
	}
	if code := a.closeHostedSessionAs(actor, ref); code != "terminal_read_only" {
		t.Fatalf("member closed the delegated terminal: %s", code)
	}
	if _, code = run(agentA, map[string]any{"command": "hostname", "decisionId": first}); code != "approval_expired" {
		t.Fatalf("approval was reused: %s", code)
	}
	m, _ = run(agentA, map[string]any{"command": "uptime"})
	rejected, _ := m["decisionId"].(string)
	answer(rejected, "reject")
	if _, code = run(agentA, map[string]any{"command": "uptime", "decisionId": rejected}); code != "approval_rejected" {
		t.Fatalf("rejected card: %s", code)
	}
	m, _ = run(agentA, map[string]any{"command": "date"})
	window, _ := m["decisionId"].(string)
	answer(window, "allow30")
	if m, code = run(agentA, map[string]any{"command": "date", "decisionId": window, "sessionRef": ref}); code != "" || m["sessionRef"] != ref {
		t.Fatalf("approved window command: %v %s", m, code)
	}
	if m, code = run(agentA, map[string]any{"command": "id", "sessionRef": ref}); code != "" || m["stdout"] != "ran:id\n" {
		t.Fatalf("30-minute approval did not cover the same agent: %s", code)
	}
	if _, code = run(agentB, map[string]any{"command": "id"}); code != "approval_required" {
		t.Fatalf("30-minute approval leaked to another agent: %s", code)
	}

	key := actor + "\x00retry"
	running := make(chan string, 1)
	go func() {
		_, code := run(agentA, map[string]any{"command": "sleep", "sessionRef": ref, "idempotencyKey": "retry"})
		running <- code
	}()
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(5 * time.Millisecond) {
		a.hostedTerms.mu.Lock()
		_, started := a.hostedTerms.runs[key]
		a.hostedTerms.mu.Unlock()
		if started || time.Now().After(deadline) {
			break
		}
	}
	if m, code = run(agentA, map[string]any{"command": "sleep", "idempotencyKey": "retry"}); code != "ssh_command_running" || m["sessionRef"] != ref {
		t.Fatalf("replayed key while running: %v %s", m, code)
	}
	if code := <-running; code != "" {
		t.Fatalf("idempotent command: %s", code)
	}
	if m, code = run(agentA, map[string]any{"command": "sleep", "idempotencyKey": "retry"}); code != "" || m["exitStatus"] != float64(0) {
		t.Fatalf("finished key did not return the same result: %v %s", m, code)
	}

	replaced, replacedAttempts := newSSHFixture(t, password, nil)
	a.sshDialContext = func(ctx context.Context, network, _ string) (net.Conn, error) {
		return (&net.Dialer{}).DialContext(ctx, network, replaced.Addr().String())
	}
	if _, code = run(agentA, map[string]any{"command": "hostname"}); code != "ssh_host_key_changed" || replacedAttempts.Load() != 0 {
		t.Fatalf("changed host identity: %s, attempts=%d", code, replacedAttempts.Load())
	}
	stored, err := findSSHServer(ctx, a.sshDB, s.ServerID, false)
	if err != nil {
		t.Fatal(err)
	}
	sshFixtureRequest(t, router, http.MethodPost, path+"/state", wire.SSHServerStateRequest{
		ExpectedVersion: stored.Version, State: "disabled",
	}, http.StatusOK, nil)
	if _, code = run(agentA, map[string]any{"command": "id", "sessionRef": ref}); code != "ssh_server_disabled" {
		t.Fatalf("disabled server still ran a command: %s", code)
	}
}
