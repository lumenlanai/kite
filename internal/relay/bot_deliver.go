package relay

import (
	"context"
	"errors"
	"net/url"
	"slices"
	"strconv"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) broadcastBotEvent(owner string, event wire.BotEvent) {
	frame, err := wire.NewFrame(wire.TypeBotEvent, event)
	if err == nil {
		a.hub.BroadcastFilteredConn(frame, func(c *wsConn) bool { return c.actor == owner && c.userWeb && c.botsCap })
	}
}

func (a *App) botChanged(row botRow, kind string) {
	event := wire.BotEvent{Kind: kind, BotID: row.BotID}
	// 与读接口给同一份视图：在线、本月次数、最近一次运行都是现算的，库里那一行没有。
	if view, err := a.botView(a.backgroundParent(), row); err == nil {
		event.Bot = &view
	}
	a.broadcastBotEvent(row.Owner, event)
}

func (a *App) botRunChanged(run botRunRow) {
	a.broadcastBotEvent(run.Owner, wire.BotEvent{Kind: "run.changed", BotID: run.BotID, Run: &run.BotRunView})
}

func botResultKey(run botRunRow) string {
	return archivestore.UserKey(run.Owner, "bots") + "/" + run.BotID + "/" + run.RunID + "-" + strconv.Itoa(run.Attempt) + ".md"
}

func (a *App) writeBotResult(ctx context.Context, run botRunRow, text string) (string, error) {
	if err := scanDossierText(run.RunID, text); err != nil {
		return "", err
	}
	if a.groupObjects == nil || a.groupObjects.store == nil {
		return "", errObjectStoreUnavailable
	}
	if err := a.groupObjects.store.Put(ctx, botResultKey(run), []byte(text), "text/markdown; charset=utf-8"); err != nil {
		return "", err
	}
	return "/v1/bots/" + url.PathEscape(run.BotID) + "/runs/" + url.PathEscape(run.RunID) + "/result", nil
}

func (a *App) readBotResult(ctx context.Context, run botRunRow) (string, error) {
	if run.ResultRef == "" {
		return run.Summary, nil
	}
	if a.groupObjects == nil || a.groupObjects.store == nil {
		return "", errObjectStoreUnavailable
	}
	body, err := a.groupObjects.store.Get(ctx, botResultKey(run))
	return string(body), err
}

func (a *App) groupPostAsBot(ctx context.Context, owner, groupID, botMemberID, runID, text, fullText string) (groupMessage, error) {
	var message groupMessage
	text, err := checkedGroupText(text, 64<<10)
	if err != nil {
		return message, err
	}
	state, err := a.groupMutate(ctx, owner, groupID, func(tx *groupTransaction) error {
		old, exists, err := tx.byIdem(runID)
		if err != nil {
			return err
		}
		if exists && old.AuthorKind == "bot" && old.AuthorMemberID == botMemberID {
			message = old
			return nil
		}
		member := tx.state.Members[botMemberID]
		if member.Kind != "bot" || member.LeftAt != nil {
			return errBotGroupNotMember
		}
		if tx.state.Topic.State != "discussing" && tx.state.Topic.State != "paused" {
			return errBotGroupTopicClosed
		}
		m := groupMessage{GroupMessageView: wire.GroupMessageView{
			Kind: "say", AuthorKind: "bot", AuthorMemberID: botMemberID, Text: botClip(text, 600),
		}, IdemKey: runID}
		if fullText != "" {
			path := groupFolder("speech") + "/" + strconv.FormatUint(tx.state.NextSeq, 10) + ".md"
			file, err := a.groupWriteFile(tx, path, fullText, "bot", botMemberID, nil, true)
			if err != nil {
				return err
			}
			m.FullPath, m.FullVersion, m.FullLink, m.Truncated = file.Path, file.Version, file.Link, true
		}
		message = tx.appendMessage(m)
		tx.state.touch()
		return nil
	})
	if errors.Is(err, errGroupNotFound) {
		err = errBotGroupNotMember
	}
	if err == nil && len(state.Messages) != 0 {
		a.groupPublish(ctx, state)
	}
	return message, err
}

func (a *App) deliverBotRun(ctx context.Context, run botRunRow) error {
	bot, err := a.bots.get(ctx, run.Owner, run.BotID)
	if err != nil && !errors.Is(err, errBotNotFound) {
		return err
	}
	receipts := slices.Clone(run.Delivered)
	hasReceipt := func(target string) bool {
		return slices.ContainsFunc(receipts, func(receipt wire.BotDeliveryReceipt) bool { return receipt.Target == target })
	}
	record := func(receipt wire.BotDeliveryReceipt) error {
		updated, changed, err := a.bots.casRun(ctx, run.Owner, run.RunID, "delivering", "delivering", func(row *botRunRow) {
			if !slices.ContainsFunc(row.Delivered, func(old wire.BotDeliveryReceipt) bool { return old.Target == receipt.Target }) {
				row.Delivered = append(row.Delivered, receipt)
			}
		})
		if changed {
			receipts = updated.Delivered
		}
		return err
	}
	if !run.Quiet && bot.BotID != "" {
		if bot.Deliver.GroupID != "" && !hasReceipt("group") {
			receipt := wire.BotDeliveryReceipt{Target: "group"}
			var body string
			if run.ResultRef != "" {
				body, err = a.readBotResult(ctx, run)
			}
			if err == nil {
				var message groupMessage
				message, err = a.groupPostAsBot(ctx, run.Owner, bot.Deliver.GroupID, bot.GroupMemberID, run.RunID, run.Summary, body)
				receipt.Ref = strconv.FormatUint(message.Seq, 10)
			}
			if err != nil {
				receipt.Ref = ""
				receipt.Error = botDeliveryError(err)
			}
			if err := record(receipt); err != nil {
				return err
			}
		}
		if bot.Deliver.Decide && !hasReceipt("decide") {
			id := "bk_" + run.RunID
			receipt := wire.BotDeliveryReceipt{Target: "decide", Ref: id}
			_, _, decisionErr := a.recordReviewDecision(ctx, run.Owner, wire.ReviewRequest{
				ReqID: id, Question: run.Summary, Context: run.ResultRef, Persistent: true, Options: []string{choiceStored("acknowledge")},
			}, "", bot.Name)
			if decisionErr != nil {
				receipt.Ref, receipt.Error = "", botDeliveryError(decisionErr)
			}
			if err := record(receipt); err != nil {
				return err
			}
		}
	}
	// 通知单算：「每次跑完」和「有异常才」不认静默回复，只有智能体报了一切正常才不发。
	notify := bot.Deliver.Notify && !run.Quiet
	switch bot.Deliver.NotifyWhen {
	case wire.BotNotifyAlways:
		notify = true
	case wire.BotNotifyIssues:
		notify = !run.AllOK
	case wire.BotNotifyNever:
		notify = false
	}
	if notify && bot.BotID != "" && !hasReceipt("notify") {
		body := run.Summary
		if run.Quiet {
			body = agenttext.T(a.accountAgentLocale(run.Owner), "bot.notify.result.quiet", nil)
		}
		ref, delivered := a.botNotice(ctx, "bot.result", run, body)
		receipt := wire.BotDeliveryReceipt{Target: "notify", Ref: ref}
		if !delivered {
			receipt.Error = "request_unavailable"
		}
		if err := record(receipt); err != nil {
			return err
		}
	}
	now := a.botNow()
	run, changed, err := a.bots.casRun(ctx, run.Owner, run.RunID, "delivering", "done", func(r *botRunRow) {
		r.FinishedAt, r.UpdatedAt = &now, now
	})
	if err != nil || !changed {
		return err
	}
	a.botRunChanged(run)
	return a.settleBotRun(ctx, run)
}

func botDeliveryError(err error) string {
	switch {
	case errors.Is(err, errBotGroupTopicClosed), errors.Is(err, errBotGroupNotMember):
		return err.Error()
	default:
		return "request_unavailable"
	}
}
