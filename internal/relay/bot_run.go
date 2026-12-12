package relay

import (
	"context"
	"database/sql"
	"errors"
	"math"
	"slices"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/redact"
	"github.com/lumenlanai/kite/wire"
)

type botClaimRepository interface {
	TryAcquireSubjectClaim(context.Context, ResourceClaim, time.Time) (bool, error)
	ReleaseSubjectClaim(context.Context, string, string) error
}

func (a *App) acquireBotClaim(ctx context.Context, b botRow, r botRunRow, id string, now time.Time) (bool, error) {
	repo, ok := a.actionRuntime.(botClaimRepository)
	if !ok {
		return false, errActionRuntimeInvalid
	}
	limit, _, denial := a.gateProvider().Concurrency(ctx, b.Owner, b.MachineID)
	if denial != nil {
		return false, nil
	}
	capacity := accountLimitForDispatch(limit)
	if capacity < 1 {
		return false, nil
	}
	return repo.TryAcquireSubjectClaim(ctx, ResourceClaim{
		ID: id, Owner: b.Owner, DelegatedTaskID: "bot:" + r.RunID, Attempt: 1, LeaseOwner: id,
		LeaseUntil: now.Add(time.Duration(b.Limits.RunMinutes+2) * time.Minute),
		Demands: []ResourceDemand{
			{Key: actionAgentSlotKey(b.Owner, b.MachineID, b.Agent), Mode: ResourceShared, Units: 1, Capacity: 1},
			{Key: actionResourceKey("account-slot", b.Owner), Mode: ResourceShared, Units: 1, Capacity: capacity},
		},
	}, now)
}

func (a *App) releaseBotClaim(ctx context.Context, owner, id string) error {
	if id == "" {
		return nil
	}
	if repo, ok := a.actionRuntime.(botClaimRepository); ok {
		return repo.ReleaseSubjectClaim(ctx, owner, id)
	}
	return errActionRuntimeInvalid
}

func (a *App) dispatchQueued(ctx context.Context, now time.Time) error {
	rows, err := a.bots.work(ctx, "state='queued'", nil, func(r botRunRow) bool { return r.State == "queued" })
	if err != nil {
		return err
	}
	for _, run := range rows {
		if err := a.startBotRun(ctx, run, now); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) startBotRun(ctx context.Context, run botRunRow, now time.Time) error {
	bot, err := a.bots.get(ctx, run.Owner, run.BotID)
	if errors.Is(err, errBotNotFound) {
		return a.finishBotRun(ctx, run, "failed", "bot_not_found", "", nil, nil, now)
	}
	if err != nil {
		return err
	}
	if !a.botMachineOnline(bot.Owner, bot.MachineID) {
		return a.finishBotRun(ctx, run, "failed", "machine_offline", "", nil, nil, now)
	}
	machine, _ := a.registry.Get(bot.MachineID)
	if conn, ok := a.hub.DaemonConn(bot.MachineID); !ok || !conn.botRunCap {
		return a.finishBotRun(ctx, run, "failed", "bot_machine_outdated", "", nil, nil, now)
	}
	cap := botMachineAgent(machine, bot.Agent)
	if cap == nil {
		return a.finishBotRun(ctx, run, "failed", "bot_agent_unsupported", "", nil, nil, now)
	}
	if now.Sub(run.UpdatedAt) >= 30*time.Minute {
		return a.finishBotRun(ctx, run, "failed", "slot_timeout", "", nil, nil, now)
	}
	if run.ClaimID != "" {
		return nil
	}
	claimID := groupIDWithPrefix("bc_")
	// Persist the prospective ID first so takeover can release a claim acquired
	// immediately before the process stops.
	run, changed, err := a.bots.casRun(ctx, run.Owner, run.RunID, "queued", "queued", func(r *botRunRow) {
		r.ClaimID = claimID
	}, func(r botRunRow) bool { return r.ClaimID == "" })
	if err != nil || !changed {
		return err
	}
	acquired, acquireErr := a.acquireBotClaim(ctx, bot, run, claimID, now)
	if !acquired {
		_, _, err := a.bots.casRun(ctx, run.Owner, run.RunID, "queued", "queued", func(r *botRunRow) { r.ClaimID = "" },
			func(r botRunRow) bool { return r.ClaimID == claimID })
		return errors.Join(acquireErr, err)
	}
	run, changed, err = a.bots.casRun(ctx, run.Owner, run.RunID, "queued", "running", func(r *botRunRow) {
		r.Carrier, r.StartedAt, r.UpdatedAt = cap.Carrier, &now, now
		if !cap.Model && bot.Model != "" {
			r.Unapplied = append(r.Unapplied, "model")
		}
		if !cap.Effort && bot.Effort != "" {
			r.Unapplied = append(r.Unapplied, "effort")
		}
		if !cap.Tools && len(bot.Services) != 0 {
			r.Unapplied = append(r.Unapplied, "services")
		}
	}, func(r botRunRow) bool { return r.ClaimID == claimID })
	if err != nil || !changed {
		return errors.Join(err, a.releaseBotClaim(ctx, bot.Owner, claimID))
	}
	a.botRunChanged(run)
	a.botWaiters.Store(run.RunID, struct{}{})
	go func() {
		runCtx := a.backgroundParent()
		if cap.Carrier == "acp" {
			a.startBotACPRun(runCtx, bot, run, *cap)
			return
		}
		defer a.botWaiters.Delete(run.RunID)
		a.runBotHeadless(runCtx, bot, run, *cap)
	}()
	return nil
}

func (a *App) runBotHeadless(ctx context.Context, b botRow, r botRunRow, cap wire.AgentAutomationCap) {
	var model, effort string
	if cap.Model {
		model = b.Model
	}
	if cap.Effort {
		effort = b.Effort
	}
	result, err := a.callHeadlessLead(ctx, headlessLeadCall{
		Kind: HeadlessKindBot, BotRunID: r.RunID, Owner: b.Owner, MachineID: b.MachineID, Agent: b.Agent, Workspace: b.Workdir,
		Model: model, Effort: effort, Prompt: a.botPrompt(ctx, b, r, cap),
		Timeout: time.Duration(b.Limits.RunMinutes) * time.Minute, PermissionMode: "automation", MaxAttempts: 1,
		Title: b.Name, MaxBudgetUSD: float64(b.Limits.RunUSDMicros) / 1e6,
	}, func(current botRunRow) bool { return current.Attempt == r.Attempt && current.ClaimID == r.ClaimID })
	now := a.botNow()
	var cost *int64
	if result.CostUSD != nil && *result.CostUSD >= 0 && *result.CostUSD < float64(math.MaxInt64)/1e6 {
		micros := int64(math.Round(*result.CostUSD * 1e6))
		cost = &micros
	}
	if err == nil {
		if cost != nil && b.Limits.RunUSDMicros > 0 && *cost > b.Limits.RunUSDMicros {
			_ = a.finishBotRun(ctx, r, "failed", "bot_limit_reached", "", cost, result.UnappliedOptions, now)
			return
		}
		_ = a.finishBotRun(ctx, r, "delivering", "", result.Raw, cost, result.UnappliedOptions, now)
		return
	}
	reason := result.ErrorCode
	if reason == "" {
		switch {
		case result.Status != "" && result.Status != wire.RemoteStatusError:
			reason = result.Status
		case !a.botMachineOnline(b.Owner, b.MachineID):
			reason = "bot_daemon_lost"
		default:
			reason = headlessAuditErrorCode(err)
		}
	}
	if result.Status == "" || result.Status == wire.RemoteStatusError {
		if botRetryable(reason) && r.Attempt < r.MaxAttempts {
			_ = a.retryBotRun(ctx, r, reason, now, false)
			return
		}
	}
	_ = a.finishBotRun(ctx, r, "failed", reason, "", cost, result.UnappliedOptions, now)
}

func botRetryable(reason string) bool {
	switch reason {
	case wire.RemoteAgentErrorProcessFailed, wire.RemoteAgentErrorResultMissing, wire.RemoteAgentErrorStartFailed, "bot_daemon_lost":
		return true
	}
	return false
}

func (a *App) botPrompt(ctx context.Context, b botRow, r botRunRow, cap wire.AgentAutomationCap) string {
	var prompt strings.Builder
	english := a.accountAgentLocale(b.Owner) == agenttext.EN
	if english {
		prompt.WriteString("You are running the automation below. Read local files only. Do not run commands.")
		if cap.Tools {
			prompt.WriteString(" Use Kite read tools and the services selected for this automation. Writes, spending and deletions need the user's confirmation.")
		}
		prompt.WriteString(" If there is nothing to report, reply only NO_REPLY. Otherwise provide a summary of at most 600 characters and optional details.\n\n")
	} else {
		prompt.WriteString("你是这次自动化运行的智能体。电脑上的文件只读，不运行命令。")
		if cap.Tools {
			prompt.WriteString("可以用云鸢的读取工具及已配置的服务。写入、花钱或删除会交由用户确认。")
		}
		prompt.WriteString("没有要报告的事时只回复 NO_REPLY。否则先写不超过 600 字的摘要，可另附正文。\n\n")
	}
	prompt.WriteString(b.Name + "\n" + b.Brief)
	if english {
		prompt.WriteString("\n\nTrigger: " + r.Source)
	} else {
		prompt.WriteString("\n\n触发来源：" + r.Source)
	}
	if r.Event != "" {
		prompt.WriteString(" · " + r.Event + " · " + r.SourceRef)
		if text := a.botEventText(ctx, r); text != "" {
			prompt.WriteString("\n" + text)
		}
	}
	return prompt.String()
}

func (a *App) finishBotRun(ctx context.Context, r botRunRow, state, reason, text string, cost *int64, unapplied []string, now time.Time) error {
	var resultRef string
	text = strings.TrimSpace(redact.String(text))
	if state == "delivering" && len([]rune(text)) > 600 {
		var err error
		resultRef, err = a.writeBotResult(ctx, r, text)
		if err != nil {
			state, reason, text = "failed", "request_unavailable", ""
		}
	}
	updated, changed, err := a.bots.casRun(ctx, r.Owner, r.RunID, r.State, state, func(current *botRunRow) {
		current.Reason, current.UpdatedAt = reason, now
		current.CostUSDMicros = cost
		if current.StartedAt != nil {
			current.DurationMs = max(1, now.Sub(*current.StartedAt).Milliseconds())
		}
		if state == "failed" {
			current.FinishedAt = &now
		}
		current.Summary = botClip(text, 600)
		current.ResultRef = resultRef
		current.Quiet = text == "NO_REPLY"
		for _, option := range unapplied {
			if !slices.Contains(current.Unapplied, option) {
				current.Unapplied = append(current.Unapplied, option)
			}
		}
	})
	if err != nil || !changed {
		return err
	}
	a.botRunChanged(updated)
	if state == "delivering" {
		return a.deliverBotRun(ctx, updated)
	}
	return a.settleBotRun(ctx, updated)
}

func botClip(text string, limit int) string {
	runes := []rune(text)
	if len(runes) <= limit {
		return text
	}
	return string(runes[:limit-1]) + "…"
}

func (a *App) settleBotRun(ctx context.Context, r botRunRow) error {
	if err := a.releaseBotClaim(ctx, r.Owner, r.ClaimID); err != nil {
		return err
	}
	pause, err := a.bots.settleCost(ctx, r.Owner, r.BotID, r.RunID, a.botNow())
	if err != nil {
		return err
	}
	if pause != "" {
		a.botNotice(ctx, "bot.paused", r, "bot_limit_reached")
	}
	if r.State == "failed" {
		body := r.Reason
		if r.Attempt >= r.MaxAttempts && r.MaxAttempts > 1 {
			if a.accountAgentLocale(r.Owner) == agenttext.EN {
				body = "The automation failed after three attempts. Reason: " + r.Reason
			} else {
				body = "试了 3 次都没成。原因：" + r.Reason
			}
		}
		a.botNotice(ctx, "bot.failed", r, body)
	}
	if row, err := a.bots.get(ctx, r.Owner, r.BotID); err == nil {
		a.botChanged(row, "bot.changed")
	}
	return nil
}

func (a *App) retryBotRun(ctx context.Context, r botRunRow, reason string, now time.Time, relinquish bool) error {
	if r.Attempt >= r.MaxAttempts {
		return a.finishBotRun(ctx, r, "failed", reason, "", nil, nil, now)
	}
	err := a.bots.transaction(ctx, nil, func(tx *sql.Tx) error {
		b, err := a.bots.bot(ctx, tx, r.Owner, r.BotID, true)
		if err != nil {
			return err
		}
		current, err := a.bots.run(ctx, tx, r.Owner, r.RunID)
		if err != nil || current.State != r.State || current.Attempt != r.Attempt {
			return err
		}
		retry := now.Add(time.Minute)
		if r.Attempt == 2 {
			retry = now.Add(4 * time.Minute)
		}
		current.State, current.Reason, current.RetryAt, current.UpdatedAt = "retrying", reason, &retry, now
		if relinquish && b.ActiveRunID == current.RunID {
			b.ActiveRunID = ""
			if err := a.bots.saveBot(ctx, tx, b); err != nil {
				return err
			}
		}
		r = current
		return a.bots.saveRun(ctx, tx, current)
	})
	if err != nil || r.State != "retrying" {
		return err
	}
	a.botRunChanged(r)
	return a.releaseBotClaim(ctx, r.Owner, r.ClaimID)
}

func (a *App) wakeRetries(ctx context.Context, now time.Time) error {
	rows, err := a.bots.work(ctx, "state='retrying' AND retry_at<=?", []any{now}, func(r botRunRow) bool {
		return r.State == "retrying" && r.RetryAt != nil && !r.RetryAt.After(now)
	})
	if err != nil {
		return err
	}
	for _, r := range rows {
		b, err := a.bots.get(ctx, r.Owner, r.BotID)
		if errors.Is(err, errBotNotFound) || (err == nil && !a.botMachineOnline(b.Owner, b.MachineID)) {
			if err := a.finishBotRun(ctx, r, "failed", "machine_offline", "", nil, nil, now); err != nil {
				return err
			}
			continue
		}
		if err != nil {
			return err
		}
		if err := a.bots.transaction(ctx, nil, func(tx *sql.Tx) error {
			b, err := a.bots.bot(ctx, tx, r.Owner, r.BotID, false)
			if err != nil || (b.ActiveRunID != "" && b.ActiveRunID != r.RunID) {
				return err
			}
			current, err := a.bots.run(ctx, tx, r.Owner, r.RunID)
			if err != nil || current.State != "retrying" {
				return err
			}
			current.State, current.UpdatedAt, current.RetryAt = "queued", now, nil
			current.ClaimID, current.ReqID, current.SessionID, current.StartedAt = "", "", "", nil
			current.Attempt++
			b.ActiveRunID = current.RunID
			if err := a.bots.saveRun(ctx, tx, current); err != nil {
				return err
			}
			return a.bots.saveBot(ctx, tx, b)
		}); err != nil && !errors.Is(err, errBotNotFound) {
			return err
		}
	}
	return nil
}

func (a *App) botsOnLeaderStart(ctx context.Context) error {
	if a.bots == nil || !botsEnabled() {
		return nil
	}
	now := a.botNow()
	if err := a.recoverBotRuns(ctx, now, true); err != nil {
		return err
	}
	return a.dueScheduled(ctx, now)
}

func (a *App) reapStale(ctx context.Context, now time.Time) error {
	return a.recoverBotRuns(ctx, now, false)
}

func (a *App) recoverBotRuns(ctx context.Context, now time.Time, takeover bool) error {
	rows, err := a.bots.work(ctx, "state='running' OR state='delivering' OR (state='queued' AND claim_id<>'') OR (state IN ('done','failed') AND settled=0)", nil, func(r botRunRow) bool {
		return r.State == "running" || r.State == "delivering" || (r.State == "queued" && r.ClaimID != "") ||
			((r.State == "done" || r.State == "failed") && !r.Settled)
	})
	if err != nil {
		return err
	}
	for _, r := range rows {
		if _, waiting := a.botWaiters.Load(r.RunID); waiting {
			continue
		}
		switch r.State {
		case "delivering":
			err = a.deliverBotRun(ctx, r)
		case "done", "failed":
			err = a.settleBotRun(ctx, r)
		case "queued":
			if takeover {
				if err = a.releaseBotClaim(ctx, r.Owner, r.ClaimID); err == nil {
					_, _, err = a.bots.casRun(ctx, r.Owner, r.RunID, "queued", "queued", func(row *botRunRow) { row.ClaimID = "" })
				}
			}
		case "running":
			b, getErr := a.bots.get(ctx, r.Owner, r.BotID)
			if !takeover && (!errors.Is(getErr, errBotNotFound) && (getErr != nil || r.StartedAt == nil ||
				now.Before(r.StartedAt.Add(time.Duration(b.Limits.RunMinutes+2)*time.Minute)))) {
				continue
			}
			if r.Carrier == "acp" {
				a.endBotACPSession(r)
			}
			err = a.retryBotRun(ctx, r, "bot_daemon_lost", now, true)
		}
		if err != nil {
			return err
		}
	}
	return nil
}
