package relay

import (
	"context"
	"database/sql"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/redact"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (s *botStore) runBySession(ctx context.Context, owner, sid string) (botRunRow, error) {
	if sid == "" {
		return botRunRow{}, errBotNotFound
	}
	if s.db != nil {
		run, err := scanBotRun(s.db.QueryRowContext(ctx, "SELECT "+botRunColumns+
			" FROM kite_bot_runs WHERE owner=? AND session_id=? ORDER BY created_at DESC LIMIT 1", owner, sid))
		if errors.Is(err, sql.ErrNoRows) {
			err = errBotNotFound
		}
		return run, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, run := range s.runs {
		if run.Owner == owner && run.SessionID == sid {
			return run, nil
		}
	}
	return botRunRow{}, errBotNotFound
}

func (a *App) startBotACPRun(ctx context.Context, b botRow, r botRunRow, cap wire.AgentAutomationCap) {
	defer a.botWaiters.Delete(r.RunID)
	key := "automation:" + r.RunID + ":" + botJSON(r.Attempt)
	sid := sessionCommandSessionID(r.Owner, key)
	events := make(chan string, 4)
	a.botACPEvents.Store(sid, events)
	defer a.botACPEvents.Delete(sid)
	requestID := "mcp_" + sessionCommandID(r.Owner, key)
	a.botACPStarts.Store(requestID, botACPStart{machine: b.MachineID, events: events})
	defer a.botACPStarts.Delete(requestID)
	var err error
	r, changed, err := a.bots.casRun(ctx, r.Owner, r.RunID, "running", "running", func(run *botRunRow) {
		run.SessionID = sid
	})
	if err != nil || !changed {
		return
	}
	var model string
	if cap.Model {
		model = b.Model
	}
	_, code, err := a.startUserSessionClassed(b.Owner, b.MachineID, b.Agent, b.Workdir, "", model,
		a.botPrompt(ctx, b, r, cap), key, "automation", "", "",
		initialStartOptions{PermissionMode: wire.PermissionModeAttended, Purpose: wire.SessionPurposeAutomation, ToolProfile: wire.ToolProfileBot})
	if err != nil || code != "" {
		_ = a.retryBotRun(ctx, r, wire.RemoteAgentErrorStartFailed, nil, a.botNow(), false)
		return
	}
	a.botRunChanged(r)
	timeout := time.NewTimer(time.Duration(b.Limits.RunMinutes) * time.Minute)
	defer timeout.Stop()
	for {
		select {
		case kind := <-events:
			switch kind {
			case botACPMachineOffline:
				_ = a.finishBotRun(ctx, r, "failed", "machine_offline", "", nil, nil, a.botNow())
			case "start_failed":
				_ = a.retryBotRun(ctx, r, wire.RemoteAgentErrorStartFailed, nil, a.botNow(), false)
			case sessiontools.EventSessionEnded:
				_ = a.retryBotRun(ctx, r, wire.RemoteAgentErrorProcessFailed, nil, a.botNow(), false)
			case sessiontools.EventSessionIdle, "session.background":
				body := a.lastBotACPReply(ctx, r)
				a.endBotACPSession(r)
				if body == "" {
					_ = a.retryBotRun(ctx, r, wire.RemoteAgentErrorResultMissing, nil, a.botNow(), false)
				} else {
					_ = a.finishBotRun(ctx, r, "delivering", "", body, nil, nil, a.botNow())
				}
			}
			return
		case <-timeout.C:
			reason := botReasonRunTimeCap
			if !a.botMachineOnline(b.Owner, b.MachineID) {
				reason = "machine_offline" // 电脑断在别的副本上时本副本收不到断连事件，到点按离线收尾，不算超时
			} else {
				a.endBotACPSession(r)
			}
			_ = a.finishBotRun(ctx, r, "failed", reason, "", nil, nil, a.botNow())
			return
		}
	}
}

// botACPMachineOffline 由 daemon 断连事件投给本副本上等着的 ACP 自动化运行。
const botACPMachineOffline = "machine_offline"

// botACPMachineGone：电脑断开时，把这台电脑上本副本在等的 ACP 自动化运行收尾成离线。
func (a *App) botACPMachineGone(machineID string) {
	a.botACPEvents.Range(func(key, value any) bool {
		if sess, ok := a.sessions.Get(key.(string)); ok && sess.MachineID == machineID {
			select {
			case value.(chan string) <- botACPMachineOffline:
			default:
			}
		}
		return true
	})
}

type botACPStart struct {
	machine string
	events  chan string
}

func (a *App) botACPStartFailed(machine, requestID string) {
	if pending, ok := a.botACPStarts.Load(requestID); ok {
		start := pending.(botACPStart)
		if start.machine == machine {
			select {
			case start.events <- "start_failed":
			default:
			}
		}
	}
}

func (a *App) botSessionStartAdmitted(ctx context.Context, machine string, ev wire.SessionStarted) bool {
	if ev.Purpose != wire.SessionPurposeAutomation {
		return true
	}
	owner, owned, err := lookupMachineOwner(a.authn, machine)
	if err != nil || !owned || owner == "" || ev.StartedBy != owner || a.bots == nil {
		return false
	}
	run, err := a.bots.runBySession(ctx, owner, ev.SessionID)
	return err == nil && run.State == "running" && run.Carrier == "acp"
}

func (a *App) botACPOnSessionEvent(_ string, event AgentEvent) {
	switch event.Kind {
	case sessiontools.EventSessionIdle, "session.background", sessiontools.EventSessionEnded:
		if listener, ok := a.botACPEvents.Load(event.SessionID); ok {
			select {
			case listener.(chan string) <- event.Kind:
			default:
			}
		}
	}
}

func (a *App) routeAutomationEvent(event AgentEvent) bool {
	if event.SessionID == "" {
		return false
	}
	session, ok := a.sessions.Get(event.SessionID)
	if !ok || session.Purpose != wire.SessionPurposeAutomation {
		return false
	}
	a.botACPOnSessionEvent(event.Owner, event)
	return true
}

func (a *App) lastBotACPReply(ctx context.Context, r botRunRow) string {
	read, err := a.navToolRead(ctx, r.Owner, sessionToolArgs{SessionID: r.SessionID, Limit: 100})
	if err != nil {
		return ""
	}
	if conversation, ok := read.(wire.ConversationRead); ok {
		for i := len(conversation.Items) - 1; i >= 0; i-- {
			item := conversation.Items[i]
			if item.Kind == "text" && strings.TrimSpace(item.Text) != "" {
				return item.Text
			}
		}
	}
	return ""
}

func (a *App) endBotACPSession(r botRunRow) {
	if sess, ok := a.sessions.Get(r.SessionID); ok && sess.StartedBy == r.Owner && sess.Purpose == wire.SessionPurposeAutomation && sess.EndedAt == nil {
		a.killDaemonSession(sess.MachineID, r.SessionID)
	}
}

// 运行行 blocked 每行存「码:对象」，网页按码查文案（automations.run.blocked*）。
const (
	botBlockedWrite    = "write"
	botBlockedAsk      = "ask"
	botBlockedOther    = "other"
	botBlockedOpsLimit = "ops_limit"
	botBlockedAttended = "attended"
)

func botBlockedForAction(action string) string {
	switch action {
	case "edit", "delete", "move", "execute", "switch_mode":
		return botBlockedWrite
	case "ask":
		return botBlockedAsk
	}
	return botBlockedOther
}

func (a *App) appendBotBlocked(ctx context.Context, owner, runID, code, subject string) {
	if a.bots == nil {
		return
	}
	text := code + ":" + redact.String(subject)
	_, _, _ = a.bots.casRun(ctx, owner, runID, "running", "running", func(r *botRunRow) {
		if len(r.Blocked) < 20 {
			r.Blocked = append(r.Blocked, botClip(text, 120))
		}
	})
}

func (a *App) botACPPermissionAuto(machine string, ev wire.PermissionAuto) {
	if ev.Decision != wire.DecisionDenyOnce || a.bots == nil {
		return
	}
	sess, ok := a.sessions.Get(ev.SessionID)
	if !ok || sess.MachineID != machine || sess.Purpose != wire.SessionPurposeAutomation {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	r, err := a.bots.runBySession(ctx, sess.StartedBy, ev.SessionID)
	if err == nil {
		a.appendBotBlocked(ctx, r.Owner, r.RunID, botBlockedForAction(ev.Action), ev.Command)
	}
}
