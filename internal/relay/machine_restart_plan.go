package relay

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sort"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	kitids "github.com/lumenlanai/kite/kit/ids"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/web/shared"
	"github.com/lumenlanai/kite/wire"
)

type restartAction struct {
	ID       string `json:"id"`
	Codename string `json:"codename"`
}
type restartSession struct {
	ID        string         `json:"id"`
	Title     string         `json:"title"`
	Action    *restartAction `json:"action,omitempty"`
	Agent     string         `json:"agent"`
	Resumable bool           `json:"resumable"`
}
type manualRestartStep struct {
	OS    string `json:"os"`
	Label string `json:"label"`
	Cmd   string `json:"cmd"`
}
type machineRestartPlan struct {
	ActiveRemoteCommands     []wire.ActiveRemoteCommand `json:"activeRemoteCommands"`
	RemoteCommandsDisconnect bool                       `json:"remoteCommandsDisconnect"`
	Mode                     string                     `json:"mode"`
	IdleSessionsDisconnect   bool                       `json:"idleSessionsDisconnect"`
	PendingRestartID         string                     `json:"pendingRestartId,omitempty"`
	MachineID                string                     `json:"machineId"`
	Method                   string                     `json:"method"`
	Reason                   string                     `json:"reason,omitempty"`
	Sessions                 []restartSession           `json:"sessions"`
	HostedActions            []restartAction            `json:"hostedActions"`
	ManualSteps              []manualRestartStep        `json:"manualSteps"`
	PlanToken                string                     `json:"planToken,omitempty"`
	ExpiresAt                time.Time                  `json:"expiresAt,omitzero"`
}
type restartFrozen struct {
	Plan        machineRestartPlan `json:"plan"`
	StartedAt   string             `json:"startedAt"`
	ConnectedAt time.Time          `json:"connectedAt"`
	Mode        string             `json:"mode,omitempty"`
}

// Snapshot all affected work, including conversations belonging to other actions.
// Owner-only: a machine restart cannot safely be scoped to just the caller's session.
func (a *App) restartSnapshot(ctx context.Context, owner, id string) (restartFrozen, error) {
	m, err := a.ownedMachine(owner, id)
	if err != nil {
		return restartFrozen{}, err
	}
	if !machineInCredentialScope(ctx, id) {
		return restartFrozen{}, errors.New("machine_scope_denied")
	}
	p := machineRestartPlan{ActiveRemoteCommands: []wire.ActiveRemoteCommand{}, RemoteCommandsDisconnect: true, IdleSessionsDisconnect: true, MachineID: id, Method: "daemon", Sessions: []restartSession{}, HostedActions: []restartAction{}, ManualSteps: []manualRestartStep{}}
	var all []manualRestartStep
	if json.Unmarshal(shared.MachineRestartCommands, &all) != nil {
		return restartFrozen{}, errors.New("request_unavailable")
	}
	for _, s := range all {
		if m.OS == s.OS || m.OS != "linux" && m.OS != "darwin" && m.OS != "windows" {
			p.ManualSteps = append(p.ManualSteps, s)
		}
	}
	if !a.hub.DaemonOnline(id) {
		p.Method = "manual"
		p.Reason = "machine_offline"
	} else if !a.hub.DaemonSupportsRestartPlan(id) {
		p.Method = "manual"
		p.Reason = "restart_plan_unsupported"
		if conn := a.hub.restartConnection(id); conn != nil {
			conn.restartMu.Lock()
			if conn.restartReconciling {
				p.Reason = "restart_audit_unavailable"
			}
			conn.restartMu.Unlock()
		}
	}
	pending := ""
	if p.Method == "daemon" {
		pending, _ = a.pendingRestartDrain(id)
	}
	p.ActiveRemoteCommands = a.restartRemoteCommands(id)
	p.PendingRestartID = pending
	hosts := map[string]bool{}
	for _, s := range a.sessions.ListByMachine(id) {
		if !s.Running {
			continue
		}
		v := restartSession{ID: s.ID, Title: a.sessionDisplayTitle(s), Agent: s.Agent, Resumable: hasScope(m.RestartResumableSessions, s.ID)}
		if s.TaskID != "" {
			t, ok, err := a.tasks.GetTask(ctx, s.TaskID)
			if err != nil {
				return restartFrozen{}, errors.New("request_unavailable")
			}
			if ok && t.Owner == owner && t.DeletedAt == nil {
				v.Action = &restartAction{ID: t.ID, Codename: t.Codename}
				if t.MainSessionID == s.ID && t.EndedAt == nil && !hosts[t.ID] {
					p.HostedActions = append(p.HostedActions, *v.Action)
					hosts[t.ID] = true
				}
			}
		}
		p.Sessions = append(p.Sessions, v)
	}
	sort.Slice(p.Sessions, func(i, j int) bool { return p.Sessions[i].ID < p.Sessions[j].ID })
	sort.Slice(p.HostedActions, func(i, j int) bool { return p.HostedActions[i].ID < p.HostedActions[j].ID })
	return restartFrozen{Plan: p, StartedAt: m.DaemonStartedAt, ConnectedAt: m.ConnectedAt}, nil
}

const approvalMachineRestart = "machine_restart"

func (a *App) planMachineRestart(ctx context.Context, owner, credential, id, mode string) (plan restartFrozen, failure error) {
	owned := false
	defer func() {
		if failure != nil {
			a.restartDenied(owner, id, owned, "preview", failure, workbenchOrigin(ctx, credential))
		}
	}()
	if a.restartPreviewLimiter != nil {
		if ok, _ := a.restartPreviewLimiter.Allow(restartSourceKey(owner, credential)); !ok {
			return restartFrozen{}, errors.New("rate_limited")
		}
	}
	if a.restartPreviewAccountLimiter != nil {
		if ok, _ := a.restartPreviewAccountLimiter.Allow(owner); !ok {
			return restartFrozen{}, errors.New("rate_limited")
		}
	}
	if mode == "" {
		mode = "now"
	}
	if mode != "now" && mode != "drain" && mode != "cancel" {
		return restartFrozen{}, errors.New("invalid_arguments")
	}
	if _, err := a.ownedMachine(owner, id); err != nil {
		return restartFrozen{}, err
	}
	owned = true
	f, err := a.restartSnapshot(ctx, owner, id)
	if err != nil {
		return restartFrozen{}, err
	}
	f.Mode, f.Plan.Mode = mode, mode
	if f.Plan.Method == "manual" {
		if mode == "cancel" {
			return restartFrozen{}, errors.New(f.Plan.Reason)
		}
		a.audit.Log(AuditEntry{Kind: AuditDaemonRestart, MachineID: id, Actor: owner, Result: "manual", Detail: f.Plan.Reason})
		return f, nil
	}
	if mode == "cancel" && f.Plan.PendingRestartID == "" {
		return restartFrozen{}, errors.New("no_pending_restart")
	}
	return f, nil
}

func (a *App) previewRestart(ctx context.Context, owner, credential, id, mode string) (machineRestartPlan, error) {
	f, err := a.planMachineRestart(ctx, owner, credential, id, mode)
	if err != nil {
		return machineRestartPlan{}, err
	}
	if credential == "delegated" || f.Plan.Method == "manual" {
		return f.Plan, nil
	}

	token, err := kitids.Random("")
	if err != nil {
		return machineRestartPlan{}, errors.New("request_unavailable")
	}
	exp := a.agentAuth.now().Add(5 * time.Minute)
	raw, _ := json.Marshal(f)
	if err := a.storeAgentPreview(ctx, digest.SHA256Hex(token), agentStartPreview{Credential: credential + "/" + owner, Tool: sessiontools.RestartMachine, Desktop: raw, Expires: exp}); err != nil {
		return machineRestartPlan{}, errors.New("request_unavailable")
	}
	f.Plan.PlanToken = token
	f.Plan.ExpiresAt = exp
	return f.Plan, nil
}

// Both surfaces use the same owner/credential-bound immutable ticket and durable
// command journal. Claim precedes dispatch: a relay crash can leave 'unconfirmed',
// but cannot dispatch the same command twice. No synthetic success after a crash.
func (a *App) confirmRestart(ctx context.Context, owner, credential, id, token, mode, key string, origin auditOrigin) (out any, failure error) {
	owned := false
	defer func() {
		if failure != nil {
			a.restartDenied(owner, id, owned, "confirm", failure, origin)
		}
	}()
	if a.isDemoActor(owner) {
		return nil, errors.New("demo_denied")
	}
	if token == "" || len(token) > 200 || key == "" || len(key) > 160 || mode != "now" && mode != "drain" && mode != "cancel" {
		return nil, errors.New("invalid_arguments")
	}
	if _, err := a.ownedMachine(owner, id); err != nil {
		return nil, err
	}
	owned = true
	if !machineInCredentialScope(ctx, id) {
		return nil, errors.New("machine_scope_denied")
	}
	args := sessionToolArgs{Key: "machine-restart:" + key, MachineID: id, Text: mode, Ref: credential + "/" + digest.SHA256Hex(token)}
	if record, ok, err := a.sessionCommands.lookup(ctx, sessionCommandID(owner, args.Key)); err != nil {
		return nil, errors.New("command_journal_unavailable")
	} else if ok {
		if record.Fingerprint != sessionCommandFingerprint(sessiontools.RestartMachine, args) {
			return nil, errors.New("idempotency_conflict")
		}
		if record.Error != "" {
			return nil, record.toolError()
		}
		return record.Result, nil
	}
	ticketArgs := sessionToolArgs{Key: "restart-ticket:" + digest.SHA256Hex(token), MachineID: id, Text: mode, Ref: credential + "/" + key}
	if record, ok, err := a.sessionCommands.lookup(ctx, sessionCommandID(owner, ticketArgs.Key)); err != nil {
		return nil, errors.New("command_journal_unavailable")
	} else if ok {
		if record.Fingerprint != sessionCommandFingerprint(sessiontools.RestartMachine+".ticket", ticketArgs) {
			return nil, errors.New("idempotency_conflict")
		}
		if record.Error != "" {
			return nil, record.toolError()
		}
		return record.Result, nil
	}
	p, err := a.loadAgentPreview(ctx, digest.SHA256Hex(token))
	if err != nil || p.Tool != sessiontools.RestartMachine || p.Credential != credential+"/"+owner {
		return nil, errors.New("invalid_confirmation")
	}
	var frozen restartFrozen
	if json.Unmarshal(p.Desktop, &frozen) != nil || frozen.Plan.MachineID != id || frozen.Mode != mode {
		return nil, errors.New("invalid_confirmation")
	}
	return a.sessionCommands.run(ctx, owner, sessiontools.RestartMachine+".ticket", ticketArgs, func() (any, error) {
		if !a.agentAuth.now().Before(p.Expires) {
			return nil, errors.New("invalid_confirmation")
		}
		return a.execRestartPlan(ctx, owner, args, frozen, origin)
	}, map[string]any{"machineId": id, "mode": mode, "requestId": sessionCommandID(owner, args.Key)})
}

func (a *App) execRestartPlan(ctx context.Context, owner string, args sessionToolArgs, frozen restartFrozen, origin auditOrigin) (any, error) {
	id, mode := frozen.Plan.MachineID, frozen.Mode
	return a.sessionCommands.run(ctx, owner, sessiontools.RestartMachine, args, func() (any, error) {
		unlock := a.lockMachineLifecycle(id)
		defer unlock()
		unlockReceipt := a.lockRestartResult(id)
		defer unlockReceipt()
		cur, err := a.restartSnapshot(ctx, owner, id)
		if err != nil {
			return nil, err
		}
		if cur.Plan.Reason == "machine_offline" {
			return nil, errors.New("machine_offline")
		}
		if mode == "cancel" && (frozen.Plan.PendingRestartID == "" || cur.Plan.PendingRestartID != frozen.Plan.PendingRestartID) {
			return nil, errors.New("preview_stale")
		}
		if !restartPlanStillAllowed(cur, frozen) {
			return nil, errors.New("preview_stale")
		}
		ids := make([]string, 0, len(frozen.Plan.Sessions))
		for _, s := range frozen.Plan.Sessions {
			ids = append(ids, s.ID)
		}
		remoteIDs := make([]string, 0, len(frozen.Plan.ActiveRemoteCommands))
		for _, command := range frozen.Plan.ActiveRemoteCommands {
			remoteIDs = append(remoteIDs, command.ID)
		}
		requestID := sessionCommandID(owner, args.Key)
		frame, err := wire.NewFrame(wire.TypeDaemonRestart, wire.DaemonRestart{RemoteCommandIDs: remoteIDs, Reason: "user-confirmed", Mode: mode, SessionIDs: ids, RequestID: requestID, TargetRequestID: frozen.Plan.PendingRestartID})
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		frame.MachineID = id
		conn := a.hub.restartConnection(id)
		if conn == nil {
			return nil, errors.New("machine_offline")
		}
		conn.restartMu.Lock()
		birth := conn.restartStartedAt
		conn.restartMu.Unlock()
		if birth == "" || birth != cur.StartedAt {
			return nil, errors.New("preview_stale")
		}
		conn.restartMu.Lock()
		if conn.restartDispatchSeq == ^uint64(0) || len(conn.restartDispatched) >= restartAuditMaxRows {
			conn.restartMu.Unlock()
			return nil, errors.New("request_unavailable")
		}
		conn.restartDispatchSeq++
		seq := conn.restartDispatchSeq
		if conn.restartDispatched == nil {
			conn.restartDispatched = map[string]uint64{}
		}
		conn.restartDispatched[requestID] = seq
		conn.restartMu.Unlock()
		var command wire.DaemonRestart
		_ = frame.Decode(&command)
		command.DispatchSeq = seq
		frame, _ = wire.NewFrame(wire.TypeDaemonRestart, command)
		frame.MachineID = id
		metadata, _ := json.Marshal(restartDispatch{StartedAt: birth, Mode: mode, SessionIDs: ids, RemoteCommandIDs: remoteIDs, Via: origin.Via})
		entry := origin.entry(AuditEntry{Kind: AuditDaemonRestart, MachineID: id, Actor: owner, Target: requestID, Result: "dispatched", Detail: string(metadata)})
		entry.Detail = string(metadata)
		if err = a.appendRestartAudit(entry); err != nil {
			return nil, errors.New("request_unavailable")
		}
		conn.restartMu.Lock()
		if conn.restartPending == nil {
			conn.restartPending = map[string]restartPending{}
		}
		conn.restartPending[requestID] = restartPending{StartedAt: birth, Rank: 1, Mode: mode}
		conn.restartMu.Unlock()
		if !conn.enqueue(frame) {
			conn.restartMu.Lock()
			delete(conn.restartPending, requestID)
			conn.restartMu.Unlock()
			_ = a.appendRestartAudit(origin.entry(AuditEntry{Kind: AuditDaemonRestart, MachineID: id, Actor: owner, Target: requestID, Result: "rejected", Detail: "machine_offline"}))
			return nil, errors.New("machine_offline")
		}
		return map[string]any{"status": "dispatched", "dispatched": true, "requestId": requestID, "machineId": id, "mode": mode, "sessionIds": ids, "remoteCommandIds": remoteIDs}, nil
	}, map[string]any{"machineId": id, "mode": mode, "requestId": sessionCommandID(owner, args.Key)})
}

// Finishing work only shrinks the victim set. Every still-live session must
// retain its previewed identity, and a new/changed hosted action needs consent.
func restartPlanStillAllowed(cur, frozen restartFrozen) bool {
	if cur.Plan.Method != "daemon" || cur.StartedAt != frozen.StartedAt || !cur.ConnectedAt.Equal(frozen.ConnectedAt) {
		return false
	}
	remoteAllowed := map[string]wire.ActiveRemoteCommand{}
	for _, command := range frozen.Plan.ActiveRemoteCommands {
		remoteAllowed[command.ID] = command
	}
	for _, command := range cur.Plan.ActiveRemoteCommands {
		if old, ok := remoteAllowed[command.ID]; !ok || old != command {
			return false
		}
	}
	allowed := map[string]restartSession{}
	for _, s := range frozen.Plan.Sessions {
		allowed[s.ID] = s
	}
	for _, s := range cur.Plan.Sessions {
		old, ok := allowed[s.ID]
		if !ok {
			return false
		}
		a, _ := json.Marshal(s)
		b, _ := json.Marshal(old)
		if string(a) != string(b) {
			return false
		}
	}
	hosts := map[string]string{}
	for _, h := range frozen.Plan.HostedActions {
		hosts[h.ID] = h.Codename
	}
	for _, h := range cur.Plan.HostedActions {
		if name, ok := hosts[h.ID]; !ok || name != h.Codename {
			return false
		}
	}
	return true
}

func restartHTTPError(c *gin.Context, err error) {
	code := http.StatusConflict
	switch err.Error() {
	case "invalid_arguments":
		code = http.StatusBadRequest
	case "invalid_confirmation":
		code = http.StatusForbidden
	case "not_found":
		code = http.StatusNotFound
	case "not_owner", "machine_scope_denied", "scope_denied":
		code = http.StatusForbidden
	case "rate_limited":
		code = http.StatusTooManyRequests
	case "request_unavailable":
		code = http.StatusServiceUnavailable
	}
	c.JSON(code, gin.H{"error": err.Error()})
}
func (a *App) getRestartPlan(c *gin.Context) {
	if !a.guardMachineOwner(c, c.Param("id"), webActor(c)) {
		a.restartDenied(webActor(c), c.Param("id"), false, "http", errors.New("not_owner"), restartHTTPOrigin(c))
		return
	}
	credential := "web"
	if isDelegatedRequest(c) {
		credential = "delegated"
	}
	p, err := a.previewRestart(c.Request.Context(), webActor(c), credential, c.Param("id"), c.DefaultQuery("mode", "now"))
	if err != nil {
		restartHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, p)
}
func (a *App) postRestartDaemon(c *gin.Context) {
	if isDelegatedRequest(c) {
		e := errors.New("scope_denied")
		a.restartDenied(webActor(c), c.Param("id"), false, "confirm", e, restartHTTPOrigin(c))
		restartHTTPError(c, e)
		return
	}
	if !a.guardMachineOwner(c, c.Param("id"), webActor(c)) {
		a.restartDenied(webActor(c), c.Param("id"), false, "http", errors.New("not_owner"), restartHTTPOrigin(c))
		return
	}
	var p struct {
		PlanToken string `json:"planToken"`
		Mode      string `json:"mode"`
		Key       string `json:"idempotencyKey"`
	}
	if c.ShouldBindJSON(&p) != nil {
		a.restartDenied(webActor(c), c.Param("id"), true, "confirm", errors.New("invalid_arguments"), restartHTTPOrigin(c))
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	out, err := a.confirmRestart(c.Request.Context(), webActor(c), "web", c.Param("id"), p.PlanToken, p.Mode, p.Key, restartHTTPOrigin(c))
	if err != nil {
		restartHTTPError(c, err)
		return
	}
	c.JSON(http.StatusOK, out)
}
func isRestartTool(name string) bool {
	return name == sessiontools.PreviewMachineRestart || name == sessiontools.RestartMachine || name == sessiontools.GetMachineRestartResult || name == sessiontools.ListActionDevices
}
func (a *App) restartToolCall(ctx context.Context, owner, credential, name string, raw json.RawMessage) (out any, failure error) {
	reported := false
	defer func() {
		if failure != nil && !reported && name != sessiontools.ListActionDevices && name != sessiontools.GetMachineRestartResult {
			a.restartDenied(owner, "", false, name, failure, workbenchOrigin(ctx, credential))
		}
	}()
	if name == sessiontools.GetMachineRestartResult {
		var p struct {
			MachineID string `json:"machineId"`
			RequestID string `json:"requestId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil {
			return nil, errors.New("invalid_arguments")
		}
		return a.restartResult(ctx, owner, p.MachineID, p.RequestID)
	}
	if name == sessiontools.ListActionDevices {
		var p struct {
			ActionID string `json:"actionId"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil {
			return nil, errors.New("invalid_arguments")
		}
		return a.actionDevices(ctx, owner, p.ActionID)
	}
	caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		caller = agentCredential{Owner: owner, ID: "user:" + owner}
	}
	if name == sessiontools.PreviewMachineRestart {
		var p struct {
			MachineID string `json:"machineId"`
			Mode      string `json:"mode"`
		}
		if jsonx.DecodeStrict(raw, &p) != nil || !validRestartMode(p.Mode) {
			return nil, errInvalidArguments
		}
		reported = true
		frozen, err := a.planMachineRestart(ctx, owner, credential, p.MachineID, p.Mode)
		if err != nil {
			return nil, err
		}
		plan := frozen.Plan
		plan.ManualSteps = nil
		out := map[string]any{
			"plan": plan, "method": plan.Method, "sessions": plan.Sessions, "hostedActions": plan.HostedActions,
			"idleSessionsDisconnect": true, "remoteCommandsDisconnect": true,
		}
		if plan.Method == "manual" {
			out["manualRequired"], out["reason"] = true, plan.Reason
		}
		return out, nil
	}
	if a.isDemoActor(owner) {
		return nil, errors.New("demo_denied")
	}
	input, err := a.consentToolInput(ctx, caller, name, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, caller, approvalMachineRestart, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var p struct {
		MachineID string `json:"machineId"`
		Mode      string `json:"mode"`
	}
	if jsonx.DecodeStrict(input.Raw, &p) != nil || !validRestartMode(p.Mode) {
		return nil, errInvalidArguments
	}
	reported = true
	frozen, err := a.planMachineRestart(ctx, owner, credential, p.MachineID, p.Mode)
	if err != nil {
		return nil, err
	}
	if frozen.Plan.Method == "manual" {
		return map[string]any{"manualRequired": true, "reason": frozen.Plan.Reason}, nil
	}
	subject := a.machineNameOnly(p.MachineID)
	ap := actionApproval{Kind: approvalMachineRestart, Payload: actionApprovalPayload{
		Kind: approvalMachineRestart, Subject: subject, Variant: p.Mode, MachineIDs: []string{p.MachineID},
	}}
	return a.createConsent(ctx, caller, id, input, ap, frozen, frozen.Plan, approvalAsk(approvalMachineRestart, p.Mode, agenttext.P{"machine": subject}), "")
}

func validRestartMode(mode string) bool {
	return mode == "now" || mode == "drain" || mode == "cancel"
}

func (a *App) executeRestartApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[restartFrozen](ap)
	if err != nil {
		return approvalFailure(err)
	}
	key := "machine-restart:" + d.ID
	args := sessionToolArgs{Key: key, MachineID: frozen.Plan.MachineID, Text: frozen.Mode, Ref: ap.Payload.Initiator.ID}
	if ap.Outcome.Attempt > 1 {
		record, found, err := a.sessionCommands.lookup(ctx, sessionCommandID(d.Owner, key))
		if err != nil {
			return approvalFailure(errors.New("storage_unavailable"))
		}
		if found && record.Error == "machine_offline" {
			if err := a.sessionCommands.forget(ctx, sessionCommandID(d.Owner, key)); err != nil {
				return approvalFailure(errors.New("storage_unavailable"))
			}
		}
	}
	out, err := a.execRestartPlan(ctx, d.Owner, args, frozen, workbenchOrigin(ctx, ap.Payload.Initiator.ID))
	if err != nil {
		return approvalFailure(err)
	}
	if receipt := decodeJournalResult(out); receipt["status"] != "dispatched" {
		return actionApprovalOutcome{Status: "unknown", Retryable: true}
	}
	return actionApprovalOutcome{Status: "started", Receipt: map[string]string{"requestId": sessionCommandID(d.Owner, key)}}
}

func (a *App) reconcileRestartApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	key := sessionCommandID(d.Owner, "machine-restart:"+d.ID)
	record, found, err := a.sessionCommands.lookup(ctx, key)
	if err != nil || !found {
		return actionApprovalOutcome{}, false
	}
	if record.Error != "" {
		return approvalFailure(record.toolError()), true
	}
	if receipt := decodeJournalResult(record.Result); receipt["status"] == "dispatched" {
		return actionApprovalOutcome{Status: "started", Receipt: map[string]string{"requestId": key}}, true
	}
	return actionApprovalOutcome{}, false
}

func restartHTTPOrigin(c *gin.Context) auditOrigin {
	origin := originFromGin(c)
	if isDelegatedRequest(c) {
		origin.Via = "source=delegated credential=delegated"
	}
	return origin
}
