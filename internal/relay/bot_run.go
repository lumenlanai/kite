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
	"github.com/lumenlanai/kite/kit/textx"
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
	// 自动化里存的模型可能是 0.51 之前的原值：按这台电脑的目录换成键再用（发送边界再换回原生写法）。
	bot.Model, _ = a.readStoredModel(ctx, bot.Owner, bot.MachineID, bot.Agent, bot.Model)
	if !a.botMachineOnline(bot.Owner, bot.MachineID) {
		return a.finishBotRun(ctx, run, "failed", "machine_offline", "", nil, nil, now)
	}
	machine, _ := a.registry.Get(bot.MachineID)
	if conn, ok := a.hub.DaemonConn(bot.MachineID); !ok || !conn.botRunCap {
		return a.finishBotRun(ctx, run, "failed", "bot_machine_outdated", "", nil, nil, now)
	}
	cap, files := botCapFor(machine, bot.Agent, bot.Files)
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
		r.Files = files
		if files == wire.BotFilesWrite {
			// 改文件的运行做到一半的事不能重做：断线或重启直接判没跑成。
			r.MaxAttempts = 1
		}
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
	mode := "automation"
	if r.Files == wire.BotFilesWrite {
		mode = string(wire.PermissionModeAutomationWrite)
	}
	result, err := a.callHeadlessLead(ctx, headlessLeadCall{
		Kind: HeadlessKindBot, BotRunID: r.RunID, Owner: b.Owner, MachineID: b.MachineID, Agent: b.Agent, Workspace: b.Workdir,
		Model: model, Effort: effort, Prompt: a.botPrompt(ctx, b, r, cap),
		Timeout: time.Duration(b.Limits.RunMinutes) * time.Minute, PermissionMode: mode, MaxAttempts: 1,
		Title: b.Name, MaxBudgetUSD: float64(b.Limits.RunUSDMicros) / 1e6,
	})
	now := a.botNow()
	var cost *int64
	if result.CostUSD != nil && *result.CostUSD >= 0 && *result.CostUSD < float64(math.MaxInt64)/1e6 {
		micros := int64(math.Round(*result.CostUSD * 1e6))
		cost = &micros
	}
	if err == nil {
		if total := botAddCost(r.CostUSDMicros, cost); total != nil && b.Limits.RunUSDMicros > 0 && *total > b.Limits.RunUSDMicros {
			_ = a.finishBotRun(ctx, r, "failed", "bot_limit_reached", "", cost, result.UnappliedOptions, now)
			return
		}
		_ = a.finishBotRun(ctx, r, "delivering", "", result.Raw, cost, result.UnappliedOptions, now)
		return
	}
	reason := result.ErrorCode
	if errors.Is(err, errHeadlessLeadStopped) {
		reason = botReasonStopped
	}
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
	if reason == wire.RemoteAgentErrorTimeout {
		reason = botReasonRunTimeCap
	}
	if result.Status == "" || result.Status == wire.RemoteStatusError {
		if botRetryable(reason) && r.Attempt < r.MaxAttempts {
			_ = a.retryBotRun(ctx, r, reason, cost, now, false)
			return
		}
	}
	_ = a.finishBotRun(ctx, r, "failed", reason, "", cost, result.UnappliedOptions, now)
}

// botReasonRunTimeCap：跑满每次最长分钟被停下（一次性调用与 ACP 同码）。
const botReasonRunTimeCap = "run_time_cap"

// botReasonStopped：用户暂停、删除或改回只看而停下。
const botReasonStopped = "stopped"

// cancelBotCall 叫停目标电脑上这次运行的进程，并叫醒 relay 这一侧的等待者。
func (a *App) cancelBotCall(r botRunRow, machineID string) {
	if r.ReqID == "" {
		return
	}
	a.headlessLeadReqs.stopWithOutcome(r.Owner, r.ReqID)
	if frame, err := wire.NewFrame(wire.TypeRemoteAgentCancel, wire.RemoteAgentCancel{ReqID: r.ReqID}); err == nil {
		a.hub.SendToDaemon(machineID, frame)
	}
}

// stopBotWriteRun 停掉自动化手上那次能改文件的运行。old 是停之前的配置。
func (a *App) stopBotWriteRun(ctx context.Context, old botRow) error {
	if old.ActiveRunID == "" {
		return nil
	}
	// 开跑与停下可能同时发生：状态换过了就按新状态再停一次。
	for range 3 {
		r, err := a.bots.getRun(ctx, old.Owner, old.ActiveRunID)
		if errors.Is(err, errBotNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		writes := r.Files == wire.BotFilesWrite || (r.State == "queued" && old.Files == wire.BotFilesWrite)
		if !writes || (r.State != "queued" && r.State != "running") {
			return nil
		}
		recorded := false
		err = a.finishBotRun(ctx, r, "failed", botReasonStopped, "", nil, nil, a.botNow(), func(stopped botRunRow) {
			recorded = true
			a.cancelBotCall(stopped, old.MachineID)
		})
		if err != nil || recorded {
			return err
		}
	}
	return nil
}

// botRunWanted：发请求前重读任务，已经停了就不发。读不到不算停下，错误原样带回。
func (a *App) botRunWanted(ctx context.Context, owner, runID string) (bool, error) {
	r, err := a.bots.getRun(ctx, owner, runID)
	if err != nil || r.State != "running" {
		return false, botGoneIsNil(err)
	}
	if r.Files != wire.BotFilesWrite {
		return true, nil
	}
	b, err := a.bots.get(ctx, owner, r.BotID)
	if err != nil {
		return false, botGoneIsNil(err)
	}
	// 暂停之后才点的试跑照跑；暂停之前就在跑的由暂停停下。
	wanted := b.State == "enabled" || (b.State == "paused" && r.Source == "try" && !r.CreatedAt.Before(b.UpdatedAt))
	return wanted && b.Files == wire.BotFilesWrite, nil
}

// botGoneIsNil：确实查无此行是答案，不是读取出错。
func botGoneIsNil(err error) error {
	if errors.Is(err, errBotNotFound) {
		return nil
	}
	return err
}

// botReasonText 把运行原因码写成账号语言的一句话，用于通知正文；认不得的码给通用说法。
func (a *App) botReasonText(owner, code string) string {
	loc := a.accountAgentLocale(owner)
	key := "bot.reason." + code
	if text := agenttext.T(loc, key, nil); text != key {
		return text
	}
	return agenttext.T(loc, "bot.reason.other", nil)
}

func botRetryable(reason string) bool {
	switch reason {
	case wire.RemoteAgentErrorProcessFailed, wire.RemoteAgentErrorResultMissing, wire.RemoteAgentErrorStartFailed,
		wire.RemoteAgentErrorUnreachable, "bot_daemon_lost":
		return true
	}
	return false
}

func (a *App) botPrompt(ctx context.Context, b botRow, r botRunRow, cap wire.AgentAutomationCap) string {
	var prompt strings.Builder
	loc := a.accountAgentLocale(b.Owner)
	intro := "bot.prompt.intro"
	if r.Files == wire.BotFilesWrite {
		intro = "bot.prompt.intro_write"
	}
	prompt.WriteString(agenttext.T(loc, intro, nil))
	if cap.Tools {
		prompt.WriteString(agenttext.T(loc, "bot.prompt.tools", nil))
	}
	reply := "bot.prompt.reply"
	switch b.Deliver.NotifyWhen {
	case wire.BotNotifyAlways:
		reply = "bot.prompt.reply_always"
	case wire.BotNotifyIssues:
		reply = "bot.prompt.reply_issues"
	}
	prompt.WriteString(agenttext.T(loc, reply, nil) + "\n\n")
	prompt.WriteString(b.Name + "\n" + b.Brief)
	prompt.WriteString("\n\n" + agenttext.T(loc, "bot.prompt.trigger", agenttext.P{"source": r.Source}))
	if r.Event != "" {
		prompt.WriteString(" · " + r.Event + " · " + r.SourceRef)
		if text := a.botEventText(ctx, r); text != "" {
			prompt.WriteString("\n" + text)
		}
	}
	return prompt.String()
}

// botAddCost 把这一次尝试报回的花费加到运行已记的花费上；没报花费的尝试不改总数。
func botAddCost(total, attempt *int64) *int64 {
	if attempt == nil {
		return total
	}
	sum := *attempt
	if total != nil {
		sum += *total
	}
	return &sum
}

// finishBotRun 的 cost 只是本次尝试的花费，累加只发生在状态真正迁移时。
// recorded 在结果一落库时就调用：叫停进程不能等收尾做完，收尾可能出错或被请求中断打断。
func (a *App) finishBotRun(ctx context.Context, r botRunRow, state, reason, text string, cost *int64, unapplied []string, now time.Time, recorded ...func(botRunRow)) error {
	var resultRef string
	text = strings.TrimSpace(redact.String(text))
	allOK := false
	if state == "delivering" {
		b, err := a.bots.get(ctx, r.Owner, r.BotID)
		if err != nil && !errors.Is(err, errBotNotFound) {
			return err
		}
		if b.Deliver.NotifyWhen == wire.BotNotifyIssues {
			text, allOK = botCutAllOK(text)
		}
	}
	if state == "delivering" && len([]rune(text)) > 600 {
		var err error
		resultRef, err = a.writeBotResult(ctx, r, text)
		switch {
		case errors.Is(err, errSecretLikeInDoc):
			state, reason, text = "failed", botReasonResultSecretLike, ""
		case err != nil:
			// 智能体已经写完：照常交付摘要，只标明全文没存下。
			reason = botReasonResultNotSaved
		}
	}
	commit, cancel := context.WithTimeout(context.WithoutCancel(ctx), botResultCommitLimit)
	defer cancel()
	updated, changed, err := a.bots.casRun(commit, r.Owner, r.RunID, r.State, state, func(current *botRunRow) {
		current.Reason, current.UpdatedAt = reason, now
		current.CostUSDMicros = botAddCost(current.CostUSDMicros, cost)
		if current.StartedAt != nil {
			current.DurationMs = max(1, now.Sub(*current.StartedAt).Milliseconds())
		}
		if state == "failed" {
			current.FinishedAt = &now
		}
		current.Summary = textx.ClipMarkdown(text, 600)
		current.ResultRef = resultRef
		current.AllOK = allOK
		current.Quiet = text == "NO_REPLY" || (allOK && text == "")
		for _, option := range unapplied {
			if !slices.Contains(current.Unapplied, option) {
				current.Unapplied = append(current.Unapplied, option)
			}
		}
	})
	if err != nil || !changed {
		return err
	}
	for _, then := range recorded {
		then(updated)
	}
	a.botRunChanged(updated)
	if state == "delivering" {
		return a.deliverBotRun(ctx, updated)
	}
	return a.settleBotRun(ctx, updated)
}

// botCutAllOK 去掉末行的 ALL_OK，并报告有没有这一行。
func botCutAllOK(text string) (string, bool) {
	cut := strings.LastIndexByte(text, '\n')
	if strings.TrimSpace(text[cut+1:]) != "ALL_OK" {
		return text, false
	}
	return strings.TrimSpace(text[:max(cut, 0)]), true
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
	loc := a.accountAgentLocale(r.Owner)
	if pause != "" {
		a.botNotice(ctx, "bot.paused", r, agenttext.T(loc, "bot.notify.paused."+pause, nil))
	}
	if r.State == "failed" && r.Reason != botReasonStopped {
		body := a.botReasonText(r.Owner, r.Reason)
		if r.Attempt >= r.MaxAttempts && r.MaxAttempts > 1 {
			body = agenttext.T(loc, "bot.notify.failed.body", agenttext.P{"n": r.Attempt, "reason": body})
		}
		a.botNotice(ctx, "bot.failed", r, body)
	}
	if row, err := a.bots.get(ctx, r.Owner, r.BotID); err == nil {
		a.botChanged(row, "bot.changed")
	}
	return nil
}

func (a *App) retryBotRun(ctx context.Context, r botRunRow, reason string, cost *int64, now time.Time, relinquish bool) error {
	if r.Attempt >= r.MaxAttempts {
		return a.finishBotRun(ctx, r, "failed", reason, "", cost, nil, now)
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
		current.CostUSDMicros = botAddCost(current.CostUSDMicros, cost)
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
	if a.bots == nil || !a.botsEnabled() {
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
			// 先记结果再叫停：取消会叫醒还在等回话的一方，它不能抢先把这次记成「已停下」。
			if r.Files == wire.BotFilesWrite && getErr == nil {
				// 能改文件的运行不重试，直接判没跑成。
				err = a.finishBotRun(ctx, r, "failed", "bot_daemon_lost", "", nil, nil, now, func(lost botRunRow) {
					a.cancelBotCall(lost, b.MachineID)
				})
			} else {
				err = a.retryBotRun(ctx, r, "bot_daemon_lost", nil, now, true)
			}
		}
		if err != nil {
			return err
		}
	}
	return nil
}
