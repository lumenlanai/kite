package relay

import (
	"context"
	"errors"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) botFollowUp(ctx context.Context, owner, runID string) (string, error) {
	unlock, err := a.botFollowUps.LockCtx(ctx, owner+":"+runID)
	if err != nil {
		return "", err
	}
	defer unlock()
	run, err := a.bots.getRun(ctx, owner, runID)
	if err != nil {
		return "", err
	}
	bot, err := a.bots.get(ctx, owner, run.BotID)
	if err != nil {
		return "", err
	}
	switch run.State {
	case "done", "failed", "missed", "skipped":
	default:
		return "", errBotRunNotFinished
	}
	if run.FollowUpSessionID != "" {
		return run.FollowUpSessionID, nil
	}
	machine, _ := a.registry.Get(bot.MachineID)
	cap := botMachineAgent(machine, bot.Agent)
	var sessionID string
	if cap != nil && cap.Resume && run.Carrier == "acp" && run.SessionID != "" {
		session, ok := a.sessions.Get(run.SessionID)
		if !ok || session.EndedAt == nil {
			return "", errBotRunNotFinished
		}
		code := a.reopenSessionAs(ctx, owner, run.SessionID, "bot_follow_up", "")
		if code != "" && code != "resuming" {
			return "", errors.New(code)
		}
		sessionID = run.SessionID
	} else {
		prompt := bot.Brief + "\n\n" + agenttext.T(a.accountAgentLocale(owner), "bot.follow_up.previous", nil) + "\n" + run.Summary
		if run.ResultRef != "" {
			prompt += "\n" + run.ResultRef
		}
		var code string
		sessionID, code, err = a.startUserSessionClassed(owner, bot.MachineID, bot.Agent, bot.Workdir, "", "", prompt,
			"bot-follow-up:"+runID, "automation_follow_up", "", "")
		if err != nil {
			return "", err
		}
		if code != "" {
			return "", errors.New(code)
		}
	}
	updated, _, err := a.bots.casRun(ctx, owner, runID, run.State, run.State, func(r *botRunRow) {
		r.FollowUpSessionID = sessionID
		r.UpdatedAt = a.botNow()
	})
	if err != nil {
		return "", err
	}
	a.botRunChanged(updated)
	return sessionID, nil
}

func botVisibleSessions(list []Session, include bool) []Session {
	if include {
		return list
	}
	out := make([]Session, 0, len(list))
	for _, s := range list {
		if s.Purpose != wire.SessionPurposeAutomation {
			out = append(out, s)
		}
	}
	return out
}
