package relay

import (
	"context"
	"errors"
	"io"
	"io/fs"
	"net"
	"net/http"
	"net/url"
	"os"
	"slices"
	"strconv"
	"time"

	"github.com/minio/minio-go/v7"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/lib/archivestore"
	"github.com/lumenlanai/kite/relay/schedule"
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
	a.broadcastBotEvent(run.Owner, wire.BotEvent{Kind: "run.changed", BotID: run.BotID, Run: run.view()})
}

// view is the run as clients get it: the stored result plus its plain-text form.
func (r botRunRow) view() *wire.BotRunView {
	view := r.BotRunView
	view.SummaryText = textx.PlainMarkdown(view.Summary)
	return &view
}

func botResultKey(run botRunRow) string {
	return archivestore.UserKey(run.Owner, "bots") + "/" + run.BotID + "/" + run.RunID + "-" + strconv.Itoa(run.Attempt) + ".md"
}

// 运行记录的两种「结果没存下」原因：前者智能体照常写完、只是全文没落盘；后者内容像密钥、整份不留。
const (
	botReasonResultNotSaved   = "result_not_saved"
	botReasonResultSecretLike = "result_secret_like"
)

// botResultRetry：一共写三次（间隔 0.5 秒、2 秒），只重写文件，不重跑智能体。
var botResultRetry = schedule.RetryPolicy{MaxAttempts: 3, InitialInterval: 500 * time.Millisecond, Multiplier: 4}

// 智能体写完之后，保存与落库不随调用方取消（否则重启会把写完的运行当掉线重跑），各自限时。
const (
	botResultSaveLimit   = 20 * time.Second
	botResultCommitLimit = 5 * time.Second
)

func (a *App) writeBotResult(caller context.Context, run botRunRow, text string) (string, error) {
	// 不记错误原文：网络与磁盘错误会带账号编号、对象键或路径。
	failed := func(step string, err error) {
		var response minio.ErrorResponse
		errors.As(err, &response)
		a.log.Warn("automation result not saved", zap.String("step", step), zap.String("objects", "bots"),
			zap.String("run", run.RunID), zap.String("code", response.Code), zap.Int("status", response.StatusCode),
			zap.String("kind", botResultErrorKind(err)))
	}
	if err := scanDossierText(run.RunID, text); err != nil {
		var found secretLikeError
		errors.As(err, &found)
		failed("content_check:"+found.Kind, err)
		return "", err
	}
	if a.groupObjects == nil || a.groupObjects.store == nil {
		failed("open_store", errObjectStoreUnavailable)
		return "", errObjectStoreUnavailable
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(caller), botResultSaveLimit)
	defer cancel()
	policy := botResultRetry
	// 调用方已取消（服务在退出）时不再等下一次重试。
	policy.Sleep = func(ctx context.Context, wait time.Duration) error {
		ctx, cancel := context.WithTimeout(ctx, wait)
		defer cancel()
		select {
		case <-caller.Done():
			return caller.Err()
		case <-ctx.Done():
			return nil
		}
	}
	err := schedule.Retry(ctx, "bot.result.write", policy, func(attempt context.Context) (bool, error) {
		err := a.groupObjects.store.Put(attempt, botResultKey(run), []byte(text), "text/markdown; charset=utf-8")
		if err == nil {
			return false, nil
		}
		failed("write", err)
		return botResultRetryable(err), err
	})
	if err != nil {
		return "", err
	}
	return "/v1/bots/" + url.PathEscape(run.BotID) + "/runs/" + url.PathEscape(run.RunID) + "/result", nil
}

func botResultErrorKind(err error) string {
	var path *fs.PathError
	var link *os.LinkError
	var network net.Error
	switch {
	case errors.As(err, &path), errors.As(err, &link): // 日志里可以放心记的归类
		return "disk"
	case errors.Is(err, context.DeadlineExceeded), errors.As(err, &network) && network.Timeout():
		return "timeout"
	case errors.As(err, &network), errors.Is(err, io.ErrUnexpectedEOF):
		return "network"
	default:
		return "other"
	}
}

// botResultRetryable：只放弃明确重试也不会好的错误，认不出的一律当暂时出错（存储与网络的错误形态列不全）。
func botResultRetryable(err error) bool {
	var response minio.ErrorResponse
	if errors.As(err, &response) && response.StatusCode >= http.StatusBadRequest && response.StatusCode < http.StatusInternalServerError {
		switch response.Code { // 与 minio 自己认作可重试的错误码一致
		case "RequestError", "RequestTimeout", "Throttling", "ThrottlingException", "RequestLimitExceeded", "RequestThrottled", "InternalError", "ExpiredToken", "ExpiredTokenException", "SlowDown", "SlowDownWrite", "SlowDownRead":
			return true
		}
		return response.StatusCode == http.StatusRequestTimeout || response.StatusCode == http.StatusTooManyRequests
	}
	return !errors.Is(err, fs.ErrPermission)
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
			Kind: "say", AuthorKind: "bot", AuthorMemberID: botMemberID, Text: textx.ClipMarkdown(text, 600),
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
	// 全文没存下时，发出去的摘要前面要带上这句话，收到的人才知道看到的不是全部。
	// 群聊页会排版，发原文；待决定和通知只能放文字，去掉标记。
	inGroup, shown := run.Summary, textx.PlainMarkdown(run.Summary)
	if run.Reason == botReasonResultNotSaved {
		notSaved := a.botReasonText(run.Owner, run.Reason)
		inGroup = textx.ClipMarkdown(notSaved+"\n\n"+inGroup, 600)
		shown = botClip(notSaved+"\n"+shown, 600)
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
				message, err = a.groupPostAsBot(ctx, run.Owner, bot.Deliver.GroupID, bot.GroupMemberID, run.RunID, inGroup, body)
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
				ReqID: id, Question: shown, Context: run.ResultRef, Persistent: true, Options: []string{choiceStored("acknowledge")},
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
		body := shown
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
