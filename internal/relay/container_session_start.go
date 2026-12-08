package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

type containerSessionEngine struct {
	host            *App
	dispatchPolicy  ext.ContainerStartPolicy
	failureObserver ext.ContainerStartObserver
	savedKeys       ext.ContainerSavedKeys
}

type resolvedContainerTargetKey struct{}

func (e *containerSessionEngine) containerSessionActionOwner(s Session) (string, error) {
	if s.StartedBy == "" && e.host.Operations() != nil && e.host.teamPolicy().TeamWorkspaceMachine(s.MachineID) {
		ctx, cancel := context.WithTimeout(e.host.Runtime().Background(), 5*time.Second)
		defer cancel()
		record, err := e.host.Records().forMachine(ctx, s.MachineID)
		if err == nil && record.Channel == "team" {
			return record.Owner, nil
		}
		if err != nil && !errors.Is(err, sql.ErrNoRows) {
			return "", err
		}
	}
	return sessionActionOwner(s, func(id string) (string, bool, error) { return e.host.Machines().Owner(id) }, e.host.Machines().VisibleTo)
}

func (e *containerSessionEngine) resolveContainerMachineStart(ctx context.Context, owner string, p *sessionToolArgs) (context.Context, error) {
	if p.ContainerID != "" {
		return ctx, nil
	}
	id, err := e.host.containerStartTargetForMachine(ctx, owner, p.MachineID)
	if err != nil || id == "" {
		return ctx, err
	}
	if caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok {
		allowed := e.host.Agents().MachineAllowed(ext.AgentCaller(caller), p.MachineID)
		if e.dispatchPolicy != nil {
			allowed = e.dispatchPolicy.SessionMachineAllowed(ext.AgentCaller(caller), owner, p.MachineID)
		}
		if caller.MachineMode == machineModeExhausted || !allowed {
			return ctx, errors.New("machine_denied")
		}
	}
	p.ContainerID = id
	return context.WithValue(ctx, resolvedContainerTargetKey{}, true), nil
}

func (e *containerSessionEngine) ReleaseContainerMember(ctx context.Context, m *ext.ContainerMemberStart) error {
	r, found, err := e.host.actionGrants.reservationOf(ctx, m.SessionID)
	if err != nil {
		return err
	}
	if !found || r.Attempt != m.Attempt || r.State != reservationStarting {
		return nil
	}
	if err := e.host.actionGrants.releaseReservation(ctx, m.SessionID, m.Attempt); err != nil {
		return err
	}
	e.host.sessions.ForgetDispatch(m.SessionID)
	e.host.revertLaneDispatch(ctx, AgentTask{ID: m.TaskID, Owner: m.TaskOwner}, m.Lane, m.SessionID)
	return nil
}
func (e *containerSessionEngine) QueueContainerMemberRelease(m *ext.ContainerMemberStart) {
	if m == nil || e.host.Timers() == nil {
		return
	}
	e.host.Timers().queueMemberRelease(m)
}

// A resolved target may carry both IDs only inside a relay-authored preview.
func (e *containerSessionEngine) resolveContainerSession(ctx context.Context, owner string, p *sessionToolArgs, request string, resume func(context.Context) error) (bool, error) {
	if p.ContainerID == "" {
		return false, nil
	}
	if e.dispatchPolicy == nil && (p.Tier != "" || p.Model != "" || p.Effort != "") {
		return false, errors.New("invalid_arguments")
	}
	if !e.host.containersAvailable() {
		return false, containerStartFailure("resolve.availability", errors.New(ext.FeatureUnavailable))
	}
	trusted, _ := ctx.Value(resolvedContainerTargetKey{}).(bool)
	if p.MachineID != "" && !trusted && !dispatchResolved(ctx) {
		return false, errors.New("invalid_arguments")
	}
	unlock, err := e.host.Timers().lockOnline(ctx, p.ContainerID)
	if err != nil {
		return false, containerStartFailure("resolve.lock", err)
	}
	defer unlock()
	v, err := e.host.Records().get(ctx, owner, p.ContainerID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			err = errors.New("not_found")
		}
		return false, containerStartFailure("resolve.lookup", err)
	}
	if v.Purpose != "interactive" || v.State == "released" {
		return false, sql.ErrNoRows
	}
	spec, _ := specFor(v.Agent)
	if p.Agent != "" && wire.VendorOf(p.Agent) != v.Agent {
		return false, errors.New("invalid_arguments")
	}
	if p.MachineID != "" && p.MachineID != v.MachineID.String {
		return false, sql.ErrNoRows
	}
	p.Agent = containerAgentName(v.Agent)
	p.Workspace = spec.Workdir
	if v.Channel == "team" {
		effective, err := e.host.teamPolicy().ResolveTeamDispatch(ctx, owner, dispatchRequest{Tier: p.Tier, Agent: p.Agent, Model: p.Model, Effort: p.Effort})
		if err != nil {
			return false, containerStartFailure("team.dispatch", err)
		}
		p.Agent, p.Model, p.Effort, p.Tier = effective.Agent, effective.Model, effective.Effort, ""
		if effective.TierFallback != nil {
			p.tierFallback = effective.TierFallback
			if resume != nil {
				if notes, ok := e.host.containerTargets.(workspaceStartNotes); ok {
					notes.RememberTeamStartNote(owner, p.ContainerID, request, effective.TierFallback)
				}
			}
		}
	}
	ready := e.host.Timers().isReady(v.ID)
	if v.State == "starting" && ready && v.MachineID.Valid {
		p.MachineID = v.MachineID.String
		return false, e.host.Operations().channelReady(ctx, v)
	}
	switch v.State {
	case "archived":
		return false, errors.New(ext.ContainerArchived)
	case "saving":
		return false, &containerAdmissionError{Code: ext.ContainerNotStopped, Container: v.ID}
	case "running", "idle":
		if !v.MachineID.Valid {
			return false, sql.ErrNoRows
		}
		if err := e.host.Operations().channelReady(ctx, v); err != nil {
			return false, err
		}
		p.MachineID = v.MachineID.String
		return false, nil
	}
	if resume == nil {
		return false, e.host.Operations().admissionPreview(ctx, v)
	}
	// Register before starting the asynchronous provider call. Online processing
	// takes the same lock, so an unusually fast enrollment cannot lose this start.
	previous := e.host.Timers().pendingStart(v.ID)
	if previous != nil && previous.powerResume {
		return false, &containerAdmissionError{Code: ext.ContainerBusy, Container: v.ID}
	}
	if previous != nil && previous.request != request && previous.member != nil {
		if err := e.ReleaseContainerMember(ctx, previous.member); err != nil {
			return false, err
		}
	}
	member, _ := ctx.Value(ext.ContainerMemberContextKey{}).(*ext.ContainerMemberStart)
	e.host.Timers().setPendingStart(v.ID, &containerPendingSession{request: request, run: resume, member: member})
	if _, err = e.host.Operations().startForSession(ctx, owner, v.ID); err != nil {
		e.host.Timers().restorePendingStart(v.ID, request, previous)
		return false, containerStartFailure("resolve.start", err)
	}
	return true, nil
}
func (e *containerSessionEngine) containerToolStart(ctx context.Context, owner string, p sessionToolArgs, dispatch func(context.Context, ext.ContainerStart) error) (sessionToolArgs, bool, error) {
	if p.ContainerID == "" {
		return p, false, nil
	}
	original := p
	request := "mcp_" + sessionCommandID(owner, p.Key)
	pending, err := e.resolveContainerSession(ctx, owner, &p, request, func(pendingCtx context.Context) (resumeErr error) {
		member, _ := ctx.Value(ext.ContainerMemberContextKey{}).(*ext.ContainerMemberStart)
		defer func() {
			if resumeErr != nil {
				e.QueueContainerMemberRelease(member)
				e.RecordContainerStartFailure(owner, "", "", wire.SessionStart{ContainerID: original.ContainerID, RequestID: request}, "tool.resume", resumeErr)
			}
		}()

		runCtx := context.WithValue(pendingCtx, resolvedContainerTargetKey{}, true)
		if caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential); ok {
			runCtx = withSessionToolAgent(runCtx, caller)
		}
		runCtx, finish, err := e.host.operationHooks().Admit(runCtx, owner)
		if err != nil {
			return containerStartFailure("tool.resume.account_admission", err)
		}
		defer finish()
		fresh, waiting, err := e.containerToolStart(runCtx, owner, original, dispatch)
		if err != nil {
			return err
		}
		if waiting {
			return containerStartFailure("tool.resume.waiting", errors.New("request_unavailable"))
		}
		if member != nil {
			if _, err = e.host.liveOwnedTask(runCtx, owner, member.TaskID); err != nil {
				return err
			}
			runCtx = context.WithValue(runCtx, ext.ContainerMemberContextKey{}, member)
		}
		runCtx = withDispatchResolved(runCtx)
		return dispatch(runCtx, fresh.containerStart())
	})
	if err != nil {
		e.RecordContainerStartFailure(owner, "", "", wire.SessionStart{ContainerID: original.ContainerID, RequestID: request}, "tool.resolve", err)
	}
	return p, pending, err
}

func (e *containerSessionEngine) PrepareWebContainerStart(actor, srcIP, ua string, cmd *webSessionStart, dispatch func(wire.Frame)) (bool, error) {
	if cmd.ContainerID == "" && cmd.Kind == "" {
		ctx, cancel := context.WithTimeout(e.host.Runtime().Background(), 15*time.Second)
		defer cancel()
		id, err := e.host.containerStartTargetForMachine(ctx, actor, cmd.MachineID)
		if err != nil || id == "" {
			return false, err
		}
		cmd.ContainerID, cmd.MachineID = id, ""
	}
	if cmd.ContainerID == "" {
		return false, nil
	}
	if cmd.Kind != "" || cmd.MachineID != "" {
		return false, errors.New("invalid_arguments")
	}
	if cmd.RequestID == "" {
		cmd.RequestID = uuid.NewString()
	}
	if len(cmd.RequestID) > 160 || strings.TrimSpace(cmd.RequestID) != cmd.RequestID {
		return false, errors.New("invalid_request_id")
	}
	original := *cmd
	p := sessionToolArgs{ContainerID: cmd.ContainerID, Agent: cmd.Agent, Workspace: cmd.Workspace, Model: cmd.Model, Effort: cmd.Effort, Tier: cmd.Tier}
	ctx, cancel := context.WithTimeout(e.host.Runtime().Background(), 15*time.Second)
	defer cancel()
	pending, err := e.resolveContainerSession(ctx, actor, &p, cmd.RequestID, func(runCtx context.Context) (resumeErr error) {
		defer func() {
			if resumeErr != nil {
				e.RecordContainerStartFailure(actor, srcIP, ua, original.SessionStart, "web.resume", resumeErr)
			}
		}()
		resumed := original
		waiting, err := e.PrepareWebContainerStart(actor, srcIP, ua, &resumed, dispatch)
		if err != nil {
			return err
		}
		if waiting {
			return containerStartFailure("web.resume.waiting", errors.New("request_unavailable"))
		}
		frame, err := wire.NewFrame(wire.TypeSessionStart, resumed.SessionStart)
		if err != nil {
			return containerStartFailure("web.resume.encode", err)
		}
		// Normal web admission and delivery still run; this marker only admits the
		// already resolved pair of IDs at the target adapter.
		dispatch(frame)
		return nil
	})
	if err != nil || pending {
		return pending, err
	}
	cmd.MachineID = p.MachineID
	cmd.Agent = p.Agent
	cmd.Workspace = p.Workspace
	cmd.Model, cmd.Effort = p.Model, p.Effort
	return false, nil
}

// Agent previews retain their existing action and per-start approval gates.
func (e *containerSessionEngine) prepareAgentContainerStart(ctx context.Context, c agentCredential, p *sessionToolArgs) error {
	if p.ContainerID == "" {
		return nil
	}
	_, err := e.resolveContainerSession(ctx, c.Owner, p, "", nil)
	return err
}

func (e *containerSessionEngine) UsesManagedContainerChannel(ctx context.Context, owner, machine, container string) bool {
	if e.host.Operations() == nil || owner == "" || container == "" {
		return false
	}
	v, err := e.host.Records().get(ctx, owner, container)
	return err == nil && v.MachineID.Valid && v.MachineID.String == machine && ext.UsesManagedGateway(v.Channel)
}

// Queue the owner's explicitly requested resume before asynchronous provisioning.
func (e *containerSessionEngine) queueContainerReopen(ctx context.Context, actor, sid string) (containerRecord, bool, error) {
	s, ok := e.host.sessions.Get(sid)
	if !ok || s.EndedAt == nil || !e.host.Sessions().AccessibleTo(actor, sid) || !e.host.Machines().Owns(actor, s.MachineID) {
		return containerRecord{}, false, nil
	}
	id, err := e.host.containerStartTargetForMachine(ctx, actor, s.MachineID)
	if err != nil || id == "" {
		return containerRecord{}, false, err
	}
	unlock, err := e.host.Timers().lockOnline(ctx, id)
	if err != nil {
		return containerRecord{}, false, err
	}
	defer unlock()
	v, err := e.host.Records().get(ctx, actor, id)
	if err != nil {
		return v, false, err
	}
	if v.State == "saving" {
		return v, false, errors.New(ext.ContainerNotStopped)
	}
	if v.State != "stopped" && v.State != "starting" {
		return v, false, nil
	}
	request := "container-resume:" + sid
	previous := e.host.Timers().tryPendingStart(id, &containerPendingSession{request: request, powerResume: true, run: func(ctx context.Context) error {
		return e.resumeAfterContainerPower(ctx, actor, s.MachineID, sid, request)
	}})
	if previous != nil {
		if previous.request == request {
			return v, true, nil
		}
		return v, false, &containerAdmissionError{Code: ext.ContainerBusy, Container: id}
	}
	if _, err := e.host.Operations().startForSession(ctx, actor, id); err != nil {
		e.host.Timers().restorePendingStart(id, request, nil)
		return v, false, err
	}
	return v, true, nil
}

func (e *containerSessionEngine) resumeAfterContainerPower(ctx context.Context, actor, machine, sid, request string) error {
	if !e.host.Sessions().AccessibleTo(actor, sid) || !e.host.activeSessionExecutionAllowed(actor, sid, "session.resume") {
		return errors.New("execution_denied")
	}
	result := wire.HistoryContinue{Reason: wire.ContinueReasonUnsupported}
	if peer, ok := e.host.containerPeer(machine, actor); ok && peer.sessionResumeCheckCap {
		result = e.host.probeResumeAvailability(ctx, actor, sid, peer.admissionGen)
		if result.Available {
			if code := e.host.reopenSessionAs(ctx, actor, sid, "container-power", "", peer.admissionGen); code != "" && code != "resuming" {
				e.host.streamToWeb(sid, wire.TypeSessionError, wire.SessionError{SessionID: sid, Code: code})
			}
			return nil
		}
	}
	switch result.Reason {
	case wire.ContinueReasonMachineOffline, wire.ContinueReasonCheckTimeout, wire.ContinueReasonNoRecord,
		wire.ContinueReasonUnsupported, wire.ContinueReasonWorkspaceMissing, wire.ContinueReasonNativeMissing:
	default:
		result.Reason = wire.ContinueReasonNoRecord
	}
	e.host.streamToWeb(sid, wire.TypeSessionResumeCheckResult, wire.SessionResumeCheckResult{
		SessionID: sid, RequestID: request, Available: false, Reason: result.Reason,
	})
	return nil
}

// The stage is diagnostic only; the original stable rejection code is retained.
type containerStartStageError struct {
	stage string
	err   error
}

func (e *containerStartStageError) Error() string { return e.err.Error() }
func (e *containerStartStageError) Unwrap() error { return e.err }
func containerStartFailure(stage string, err error) error {
	if err == nil {
		return nil
	}
	return &containerStartStageError{stage: stage, err: err}
}

func (e *containerSessionEngine) RecordContainerStartFailure(actor, srcIP, ua string, cmd wire.SessionStart, stage string, err error) string {
	return recordSessionTargetFailure(e.host, e.failureObserver, actor, srcIP, ua, cmd, stage, err)
}

func recordSessionTargetFailure(host *App, observer ext.ContainerStartObserver, actor, srcIP, ua string, cmd wire.SessionStart, stage string, err error) string {
	cause := redact.SafeRequestError(err)
	code := cause
	if index := strings.IndexAny(code, ": \t\n"); index >= 0 {
		code = code[:index]
	}
	if errors.Is(err, sql.ErrNoRows) {
		code = "not_found"
	}
	entryStage := stage
	var failure *containerStartStageError
	if errors.As(err, &failure) {
		stage = failure.stage
	}
	detail := map[string]any{"containerId": cmd.ContainerID, "requestId": cmd.RequestID, "code": code, "originalCode": code, "cause": cause, "stage": stage, "entryStage": entryStage}
	if observer != nil {
		observer.DescribeStartFailure(detail, stage, err)
	}
	// Unknown storage/provider errors stay internal; the web only gets a stable code.
	switch code {
	case "request_unavailable", "invalid_arguments", "invalid_request_id", "not_found", ext.FeatureUnavailable,
		ext.ContainerAccountUnavailable, ext.ContainerBusy,
		ext.ContainerNotStopped, ext.ContainerChannelUnavailable,
		ext.ContainerChannelUnsupported, ext.ContainerKeyMissing, ext.ContainerArchived, ext.ContainerStartFailed,
		"team_member_disabled", "team_models_missing", "team_model_key_missing", errTierOptionUnavailable,
		errTierNotFound, errTierNotConfigured, errTierAgentMismatch, "team_workspace_host_unavailable",
		"team_host_maintenance", "team_host_capacity_insufficient", teamCodeWorkspaceCleanupPending, "team_gateway_unavailable", "team_daemon_outdated":
	default:
		if !strings.HasPrefix(code, "team_license_") && (observer == nil || !observer.AcceptsStartCode(code)) {
			code = ext.ContainerStartFailed
		}
	}
	raw, _ := json.Marshal(detail)
	host.Runtime().Logger().Warn("container conversation start denied", zap.String("actor", actor), zap.Any("denial", detail))
	host.Audit().Log(AuditEntry{Kind: AuditSessionStart, Actor: actor, SourceIP: srcIP, UA: ua, Target: cmd.ContainerID, Result: "denied", Detail: string(raw)})
	return code
}

func (e *containerSessionEngine) DenyWebContainerStart(actor, srcIP, ua string, cmd wire.SessionStart, err error) {
	denySessionTargetStart(e.host, e.failureObserver, actor, srcIP, ua, cmd, err)
}

func denySessionTargetStart(host *App, observer ext.ContainerStartObserver, actor, srcIP, ua string, cmd wire.SessionStart, err error) {
	code := recordSessionTargetFailure(host, observer, actor, srcIP, ua, cmd, "web.prepare", err)
	// Container targets have no machine until provisioning finishes. Ownership is
	// already enforced by resolveContainerSession; never use machine visibility here.
	frame, frameErr := wire.NewFrame(wire.TypeSessionError, wire.SessionError{RequestID: cmd.RequestID, Code: code})
	if frameErr == nil {
		host.Web().Broadcast(frame, func(candidate string) bool { return actor != "" && candidate == actor })
	}
}

func (p *containerSessionEngine) ContainerSessionActionOwner(machineID, startedBy string) (string, error) {
	return p.containerSessionActionOwner(Session{MachineID: machineID, StartedBy: startedBy})
}

func (p *containerSessionEngine) QueueContainerReopen(ctx context.Context, actor, sid string) (string, string, bool, error) {
	row, pending, err := p.queueContainerReopen(ctx, actor, sid)
	return row.Owner, row.Channel, pending, err
}

func (p *containerSessionEngine) PrepareAgentContainerStart(ctx context.Context, caller ext.AgentCaller, start *ext.ContainerStart) error {
	var args sessionToolArgs
	args.applyContainerStart(*start)
	err := p.prepareAgentContainerStart(ctx, agentCredential(caller), &args)
	*start = args.containerStart()
	return err
}

func (p *containerSessionEngine) ResolveContainerMachineStart(ctx context.Context, owner string, start *ext.ContainerStart) (context.Context, error) {
	var args sessionToolArgs
	args.applyContainerStart(*start)
	ctx, err := p.resolveContainerMachineStart(ctx, owner, &args)
	*start = args.containerStart()
	return ctx, err
}

func (p *containerSessionEngine) ContainerToolStart(ctx context.Context, owner, key string, start ext.ContainerStart, dispatch func(context.Context, ext.ContainerStart) error) (ext.ContainerStart, bool, error) {
	args := sessionToolArgs{Key: key}
	args.applyContainerStart(start)
	resolved, pending, err := p.containerToolStart(ctx, owner, args, dispatch)
	return resolved.containerStart(), pending, err
}

func (e *containerSessionEngine) RespondToContainerReopenError(c *gin.Context, owner, channel string, err error) {
	if e.failureObserver != nil {
		e.failureObserver.RespondToContainerReopenError(c, owner, channel, err)
		return
	}
	containerSessionHTTPError(c, err)
}
func containerSessionHTTPError(c *gin.Context, err error) {
	code := "request_unavailable"
	status := http.StatusServiceUnavailable
	if errors.Is(err, sql.ErrNoRows) {
		code = "not_found"
		status = http.StatusNotFound
	} else if err != nil {
		switch err.Error() {
		case "invalid_arguments", "invalid_confirmation":
			status = http.StatusBadRequest
			code = err.Error()
		case "not_found", "not_owner":
			status = http.StatusNotFound
			code = err.Error()
		case ext.FeatureUnavailable, ext.ContainerPhoneRequired:
			status = http.StatusForbidden
			code = err.Error()
		case ext.ContainerAccountUnavailable:
			status = http.StatusServiceUnavailable
			code = err.Error()
		case "invalid_state", ext.ContainerBusy, ext.ContainerNotStopped, ext.ContainerChannelUnavailable, ext.ContainerChannelUnsupported, ext.ContainerKeyMissing, ext.ContainerArchived, ext.ContainerQuotaExceeded, ext.ContainerNameTaken, "preview_stale":
			status = http.StatusConflict
			code = err.Error()
		}
	}
	writeContainerHTTPError(c, status, code, err)
}

func writeContainerHTTPError(c *gin.Context, status int, code string, err error) {
	body := gin.H{"error": code}
	var admission *containerAdmissionError
	if errors.As(err, &admission) {
		if admission.Scope != "" {
			body["scope"] = admission.Scope
		}
		if admission.Container != "" {
			body["containerId"] = admission.Container
		}
	}
	c.JSON(status, body)
}

// Validate a machine projection against the durable owner and binding before
// applying container-specific key plans. A client cannot opt into this path.
func (e *containerSessionEngine) containerFrameTarget(ctx context.Context, owner, machine, vendor string, start *wire.SessionStart, kind wire.Type) (containerRecord, bool, error) {
	if e.host.registry == nil {
		return containerRecord{}, false, nil
	}
	m, ok := e.host.registry.Get(machine)
	if !ok || m.ContainerID == "" {
		return containerRecord{}, false, nil
	}
	if e.host.Operations() == nil {
		return containerRecord{}, true, errors.New(ext.FeatureUnavailable)
	}
	v, err := e.host.Records().getByID(ctx, m.ContainerID)
	if err != nil {
		return v, true, err
	}
	if owner != "" && owner != v.Owner || !v.MachineID.Valid || v.MachineID.String != machine || v.Agent != wire.VendorOf(vendor) {
		return v, true, errors.New("not_found")
	}
	if kind == wire.TypeSessionStart {
		if v.Purpose != "interactive" || start.Kind != "" || start.ContainerID != v.ID && (start.ContainerID != "" || !e.host.containerPowerAvailable()) {
			return v, true, errors.New("not_found")
		}
		spec, _ := specFor(v.Agent)
		start.ContainerID = v.ID
		start.Agent = containerAgentName(v.Agent)
		start.Workspace = spec.Workdir
	}
	if v.State != "starting" && v.State != "running" && v.State != "idle" {
		return v, true, errors.New(ext.ContainerNotStopped)
	}
	return v, true, nil
}

func (e *containerSessionEngine) ContainerKeyPlan(ctx context.Context, owner, machine, vendor string, start *wire.SessionStart, kind wire.Type) (func() (ext.DSHPlan, error), bool, error) {
	container, managed, err := e.containerFrameTarget(ctx, owner, machine, vendor, start, kind)
	if err != nil || !managed {
		return nil, managed, err
	}
	return func() (ext.DSHPlan, error) {
		var plan ext.DSHPlan
		if ext.UsesManagedGateway(container.Channel) {
			if kind == wire.TypeSessionStart || kind == wire.TypeSessionResume {
				if e.host.Tickets() == nil {
					return plan, errors.New(ext.ContainerChannelUnavailable)
				}
				if err := e.host.Tickets().issueTicket(ctx, container.Owner, container.ID); err != nil {
					return plan, err
				}
			}
			plan.Source = wire.AgentKeySourceLocal
			return plan, nil
		}
		if e.savedKeys == nil {
			return plan, errors.New(ext.ContainerKeyMissing)
		}
		return e.savedKeys.ContainerSavedKeyPlan(ctx, container.Owner, container.Agent)
	}, true, nil
}
