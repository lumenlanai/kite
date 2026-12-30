package relay

import (
	"context"
	"crypto/rand"
	"database/sql"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

type botError string

func (e botError) Error() string { return string(e) }

const (
	errBotNotFound         = botError(sessiontools.CodeBotNotFound)
	errBotRevConflict      = botError(sessiontools.CodeBotRevConflict)
	errBotAgentUnsupported = botError(sessiontools.CodeBotAgentUnsupported)
	errBotRunNotFinished   = botError(sessiontools.CodeBotRunNotFinished)
	errBotMachineUnknown   = botError(sessiontools.CodeBotMachineUnknown)
	errBotMachineOffline   = botError(sessiontools.CodeBotMachineOffline)
	errBotBusy             = botError(sessiontools.CodeBotBusy)
	errBotPaused           = botError(sessiontools.CodeBotPaused)
	errBotOverLimit        = botError(sessiontools.CodeBotOverLimit)
	errBotTooMany          = botError(sessiontools.CodeBotTooMany)
	errBotEventUnknown     = botError(sessiontools.CodeBotEventUnknown)
	errBotGroupNotMember   = botError(sessiontools.CodeBotGroupNotMember)
	errBotToolNotAllowed   = botError(sessiontools.CodeBotToolNotAllowed)
	errBotGroupTopicClosed = botError(sessiontools.CodeBotGroupTopicClosed)
)

type botFieldError struct{ field string }

func (e botFieldError) Error() string { return sessiontools.CodeBotInvalid }
func botInvalid(field string) error   { return botFieldError{field: field} }

type botCaller struct {
	owner, subject, botID, runID string
}

type botArguments struct {
	wire.BotView
	RunID             string `json:"runId"`
	IdemKey           string `json:"idemKey"`
	Before            string `json:"before"`
	Limit             int    `json:"limit"`
	ConfirmationToken string `json:"confirmationToken"`
	Timezone          string `json:"tz"`
	TimezoneSource    string `json:"source"`
	Text              string `json:"text"`
	Preview           bool   `json:"preview"`
}

// botReadTimezone backs the web-only time zone read; agents use kite_bot_options and the preview.
const botReadTimezone = "account_timezone"

func (a *App) registerBotRoutes(web *gin.RouterGroup) {
	if !a.botsEnabled() {
		return
	}
	for _, route := range []struct{ verb, path, method string }{
		{"GET", "/bots", sessiontools.BotList},
		{"POST", "/bots", sessiontools.BotCreate},
		{"GET", "/bots/options", sessiontools.BotOptions},
		{"GET", "/bots/:id", sessiontools.BotGet},
		{"POST", "/bots/:id", sessiontools.BotUpdate},
		{"POST", "/bots/:id/pause", sessiontools.BotPause},
		{"POST", "/bots/:id/resume", sessiontools.BotResume},
		{"POST", "/bots/:id/try", sessiontools.BotTry},
		{"POST", "/bots/:id/delete", sessiontools.BotDelete},
		{"GET", "/bots/:id/runs", sessiontools.BotListRuns},
		{"GET", "/bots/:id/runs/:rid", sessiontools.BotGetRun},
		{"GET", "/bots/:id/runs/:rid/result", sessiontools.BotReadResult},
		{"POST", "/bots/:id/runs/:rid/follow-up", sessiontools.BotFollowUp},
		{"GET", "/account/timezone", botReadTimezone},
		{"POST", "/account/timezone", sessiontools.SetTimezone},
	} {
		web.Handle(route.verb, route.path, a.denyDemo(route.method), a.botHTTP(route.method))
	}
}

func (a *App) botHTTP(method string) gin.HandlerFunc {
	return func(c *gin.Context) {
		var in botArguments
		if c.Request.Method != http.MethodGet {
			c.Request.Body = http.MaxBytesReader(c.Writer, c.Request.Body, 1<<20)
			if err := c.ShouldBindJSON(&in); err != nil && !errors.Is(err, io.EOF) {
				botHTTPError(c, botInvalid("body"))
				return
			}
		}
		in.BotID, in.RunID, in.Before = c.Param("id"), c.Param("rid"), c.Query("before")
		if in.IdemKey == "" {
			in.IdemKey = c.GetHeader("Idempotency-Key")
		}
		if raw := c.Query("limit"); raw != "" {
			var err error
			in.Limit, err = strconv.Atoi(raw)
			if err != nil {
				botHTTPError(c, botInvalid("limit"))
				return
			}
		}
		if method == botReadTimezone {
			in.Timezone, in.Preview = c.GetQuery("preview")
		}
		actor := webActor(c)
		if !a.isUserWebSession(c) || (c.Request.Method != http.MethodGet && !a.checkWebOrigin(c.Request)) {
			c.JSON(http.StatusForbidden, gin.H{"error": "scope_denied"})
			return
		}
		out, err := a.botDispatch(c.Request.Context(), botCaller{owner: actor, subject: "web:" + actor}, method, in)
		if err != nil {
			botHTTPError(c, err)
			return
		}
		c.JSON(http.StatusOK, out)
	}
}

func botHTTPError(c *gin.Context, err error) {
	result := gin.H{"error": err.Error()}
	status := http.StatusBadRequest
	var invalid botFieldError
	switch {
	case errors.As(err, &invalid):
		result["field"] = invalid.field
	case errors.Is(err, errBotNotFound), errors.Is(err, errBotMachineUnknown):
		status = http.StatusNotFound
	case errors.Is(err, errBotRevConflict), errors.Is(err, errBotBusy), errors.Is(err, errBotPaused),
		errors.Is(err, errBotRunNotFinished), errors.Is(err, errBotMachineOffline), errors.Is(err, errBotOverLimit):
		status = http.StatusConflict
	default:
		if strings.ContainsAny(err.Error(), " \n\t") {
			result["error"] = "request_unavailable"
			status = http.StatusServiceUnavailable
		}
	}
	c.JSON(status, result)
}

func (a *App) callBotService(ctx context.Context, caller botCaller, method string, raw json.RawMessage) (any, error) {
	var in botArguments
	if len(raw) == 0 {
		raw = json.RawMessage("{}")
	}
	if method == sessiontools.BotDelete || method == sessiontools.BotCreate || method == sessiontools.BotUpdate {
		ctx = context.WithValue(ctx, botMCPKey{}, raw)
		var fields map[string]json.RawMessage
		if json.Unmarshal(raw, &fields) != nil {
			return nil, botInvalid("arguments")
		}
		delete(fields, "idempotencyKey")
		raw, _ = json.Marshal(fields)
	}
	if err := decodeActionArguments(raw, &in); err != nil {
		return nil, botInvalid("arguments")
	}
	return a.botDispatch(ctx, caller, method, in)
}

func (a *App) botDispatch(ctx context.Context, caller botCaller, method string, in botArguments) (any, error) {
	if a.bots == nil || !a.botsEnabled() {
		return nil, errors.New("mcp_feature_off")
	}
	if caller.owner == "" {
		return nil, errBotNotFound
	}
	if caller.runID != "" {
		if !botMethodAllowed(method) || (in.BotID != "" && in.BotID != caller.botID) {
			return nil, errBotToolNotAllowed
		}
		in.BotID = caller.botID
	} else if method == sessiontools.BotPost {
		return nil, errBotToolNotAllowed
	}
	now := a.botNow()
	owner := caller.owner
	switch method {
	case sessiontools.BotOptions:
		return a.botOptions(ctx, owner)
	case botReadTimezone:
		if in.Preview {
			return a.previewAccountTimezone(ctx, owner, in.Timezone)
		}
		return a.readTimezoneView(ctx, owner)
	case sessiontools.SetTimezone:
		if in.Preview {
			return a.previewAccountTimezone(ctx, owner, in.Timezone)
		}
		if in.TimezoneSource == "" {
			in.TimezoneSource = "user"
		}
		return a.setAccountTimezone(ctx, owner, in.Timezone, in.TimezoneSource)
	case sessiontools.BotList:
		rows, err := a.bots.list(ctx, owner)
		if err != nil {
			return nil, err
		}
		out := make([]wire.BotView, 0, len(rows))
		for _, row := range rows {
			view, err := a.botView(ctx, row)
			if err != nil {
				return nil, err
			}
			out = append(out, view)
		}
		return map[string]any{"items": out}, nil
	case sessiontools.BotCreate:
		return a.botCreate(ctx, caller, in, now)
	case sessiontools.BotDelete:
		return a.botDelete(ctx, caller, in, now)
	}
	row, err := a.bots.get(ctx, owner, in.BotID)
	if err != nil {
		return nil, err
	}
	switch method {
	case sessiontools.BotGet:
		return a.botView(ctx, row)
	case sessiontools.BotUpdate:
		return a.botUpdate(ctx, caller, row, in, now)
	case sessiontools.BotPause, sessiontools.BotResume:
		return a.botSetState(ctx, row, method == sessiontools.BotResume, now)
	case sessiontools.BotTry:
		return a.botTry(ctx, row, in.IdemKey, now)
	case sessiontools.BotListRuns:
		return a.botListRuns(ctx, row, in.Before, in.Limit)
	case sessiontools.BotPost:
		if row.Deliver.GroupID == "" || row.GroupMemberID == "" {
			return nil, errBotGroupNotMember
		}
		if len(in.IdemKey) > 100 {
			return nil, botInvalid("idemKey")
		}
		if in.IdemKey == "" {
			in.IdemKey = digest.SHA256Hex(in.Text)
		}
		msg, err := a.groupPostAsBot(ctx, owner, row.Deliver.GroupID, row.GroupMemberID, "bot-post:"+caller.runID+":"+in.IdemKey, in.Text, "")
		if err != nil {
			return nil, err
		}
		return groupMessageView(row.Deliver.GroupID, msg), nil
	case sessiontools.BotGetRun, sessiontools.BotReadResult, sessiontools.BotFollowUp:
		run, err := a.bots.getRun(ctx, owner, in.RunID)
		if err != nil || run.BotID != row.BotID {
			return nil, errBotNotFound
		}
		switch method {
		case sessiontools.BotReadResult:
			text, err := a.readBotResult(ctx, run)
			return map[string]any{"text": text}, err
		case sessiontools.BotFollowUp:
			sid, err := a.botFollowUp(ctx, owner, in.RunID)
			return map[string]any{"sessionId": sid}, err
		default:
			run.Confirms, err = a.botRunConfirms(ctx, owner, run.RunID)
			return run.view(), err
		}
	}
	return nil, errBotToolNotAllowed
}

// keptWrite：这台电脑上的这家本来就是「能改文件」，电脑端暂时做不到也允许原样保存（运行时按只看跑）。
func (a *App) validateBotConfig(ctx context.Context, owner string, in *wire.BotView, keptWrite bool) error {
	in.Name = strings.TrimSpace(in.Name)
	if !groupRuneRange(in.Name, 1, 80) {
		return botInvalid("name")
	}
	if strings.TrimSpace(in.Brief) == "" || len(in.Brief) > 64<<10 {
		return botInvalid("brief")
	}
	if err := scanDossierText(in.Name, in.Brief); err != nil {
		return botInvalid("brief")
	}
	if len(in.Triggers) < 1 || len(in.Triggers) > 4 {
		return botInvalid("triggers")
	}
	for _, trigger := range in.Triggers {
		switch trigger.Kind {
		case "daily", "weekly":
			if _, err := time.Parse("15:04", trigger.Time); err != nil || len(trigger.Time) != 5 {
				return botInvalid("triggers.time")
			}
			if trigger.Kind == "weekly" && (len(trigger.Weekdays) < 1 || len(trigger.Weekdays) > 7 ||
				slices.ContainsFunc(trigger.Weekdays, func(d int) bool { return d < 1 || d > 7 })) {
				return botInvalid("triggers.weekdays")
			}
		case "once":
			if _, err := time.Parse("2006-01-02T15:04", trigger.At); err != nil {
				return botInvalid("triggers.at")
			}
		case "interval":
			if trigger.EveryMinutes < 60 || trigger.EveryMinutes > 1440 {
				return botInvalid("triggers.everyMinutes")
			}
		case "event":
			if _, ok := botEventKinds[trigger.Event]; !ok {
				return errBotEventUnknown
			}
			if trigger.Event == "group_mention" && (trigger.GroupID == "" || trigger.GroupID != in.Deliver.GroupID) {
				return botInvalid("triggers.groupId")
			}
		default:
			return botInvalid("triggers.kind")
		}
	}
	machine, ok := a.registry.Get(in.MachineID)
	if !ok || !a.ownsMachine(owner, in.MachineID) {
		return errBotMachineUnknown
	}
	switch in.Files {
	case "", wire.BotFilesReadOnly, wire.BotFilesWrite:
	default:
		return botInvalid("files")
	}
	cap, files := botCapFor(machine, in.Agent, in.Files)
	if cap == nil || (in.Files == wire.BotFilesWrite && files != wire.BotFilesWrite && !keptWrite) {
		return errBotAgentUnsupported
	}
	switch in.Deliver.NotifyWhen {
	case "":
	case wire.BotNotifyAlways, wire.BotNotifyIssues, wire.BotNotifyNever:
		in.Deliver.Notify = in.Deliver.NotifyWhen != wire.BotNotifyNever
	default:
		return botInvalid("deliver.notifyWhen")
	}
	if !groupRuneRange(in.Workdir, 1, 512) || !groupRuneRange(in.Model, 0, 120) || !groupRuneRange(in.Effort, 0, 16) {
		return botInvalid("workdir")
	}
	if len(in.Model) > wire.ModelKeyMaxLen {
		return botInvalid("model")
	}
	if in.Offline == "" {
		in.Offline = "catch_up"
	}
	if in.Offline != "skip" && in.Offline != "catch_up" {
		return botInvalid("offline")
	}
	if !in.Deliver.Notify && !in.Deliver.Decide && in.Deliver.GroupID == "" && in.Deliver.NotifyWhen != wire.BotNotifyNever {
		return botInvalid("deliver")
	}
	if in.Deliver.GroupID != "" {
		if _, err := a.groups.store.get(ctx, owner, in.Deliver.GroupID); err != nil {
			if errors.Is(err, errGroupNotFound) {
				return errBotGroupNotMember
			}
			return err
		}
	}
	if in.Limits.RunMinutes == 0 {
		in.Limits.RunMinutes = 30
	}
	if !cap.Cost && in.Limits.MonthRuns == 0 {
		in.Limits.MonthRuns = 60
	}
	if in.Limits.RunMinutes < 5 || in.Limits.RunMinutes > 60 || in.Limits.MonthRuns < 0 ||
		in.Limits.RunUSDMicros < 0 || in.Limits.MonthUSDMicros < 0 {
		return botInvalid("limits")
	}
	if in.Services == nil {
		in.Services = []string{}
	}
	return nil
}

func (a *App) botCreate(ctx context.Context, who botCaller, in botArguments, now time.Time) (any, error) {
	owner := who.owner
	if len(in.IdemKey) > 160 {
		return nil, botInvalid("idemKey")
	}
	if in.IdemKey != "" {
		existing, err := a.bots.byIdem(ctx, owner, in.IdemKey)
		if err == nil {
			return a.botView(ctx, existing)
		}
		if !errors.Is(err, errBotNotFound) {
			return nil, err
		}
	}
	view := in.BotView
	view.BotID, view.Rev = "", 0
	if raw, ok := ctx.Value(botMCPKey{}).(json.RawMessage); ok && view.Files == wire.BotFilesWrite {
		return a.requestBotWriteApproval(ctx, who, sessiontools.BotCreate, raw, func() (wire.BotView, error) {
			err := a.validateBotConfig(ctx, owner, &view, false)
			return view, err // 校验会补默认值，先校验再取
		})
	}
	if err := a.validateBotConfig(ctx, owner, &view, false); err != nil {
		return nil, err
	}
	view.BotID, view.State, view.Rev = groupIDWithPrefix("bot_"), "enabled", 1
	view.CreatedAt, view.UpdatedAt = now, now
	view.PauseKind, view.ResumeAt = "", nil
	row := botRow{BotView: view, Owner: owner, IdemKey: in.IdemKey}
	var err error
	if view.Deliver.GroupID != "" {
		row.GroupMemberID, err = a.ensureBotMember(ctx, owner, view.Deliver.GroupID, row)
		if err != nil {
			return nil, err
		}
	}
	stored, err := a.bots.create(ctx, row)
	if err != nil || stored.BotID != row.BotID {
		_ = a.removeBotMember(ctx, owner, view.Deliver.GroupID, row.GroupMemberID)
		if err != nil {
			return nil, err
		}
	}
	a.botChanged(stored, "bot.changed")
	a.wakeBots()
	return a.botView(ctx, stored)
}

func (a *App) botUpdate(ctx context.Context, who botCaller, old botRow, in botArguments, now time.Time) (any, error) {
	view := in.BotView
	view.BotID = old.BotID
	// 缺省即保留：旧网页与旧脚本不带这两项。
	if view.Files == "" {
		view.Files = old.Files
	}
	if view.Deliver.NotifyWhen == "" {
		view.Deliver.NotifyWhen = old.Deliver.NotifyWhen
	}
	keptWrite := old.Files == wire.BotFilesWrite && old.MachineID == view.MachineID && old.Agent == view.Agent
	check := func() (wire.BotView, error) {
		if old.Rev != in.Rev {
			return view, errBotRevConflict
		}
		err := a.validateBotConfig(ctx, old.Owner, &view, keptWrite)
		return view, err
	}
	if raw, ok := ctx.Value(botMCPKey{}).(json.RawMessage); ok && view.Files == wire.BotFilesWrite {
		return a.requestBotWriteApproval(ctx, who, sessiontools.BotUpdate, raw, check)
	}
	if _, err := check(); err != nil {
		return nil, err
	}
	tz, err := a.accountTimezone(ctx, old.Owner)
	if err != nil {
		return nil, err
	}
	var memberID string
	groupChanged := old.Deliver.GroupID != view.Deliver.GroupID
	if view.Deliver.GroupID != "" {
		memberID, err = a.ensureBotMember(ctx, old.Owner, view.Deliver.GroupID, botRow{BotView: view, Owner: old.Owner})
		if err != nil {
			return nil, err
		}
	}
	row, err := a.bots.update(ctx, old.Owner, old.BotID, in.Rev, now, func(b *botRow) {
		b.Name, b.Brief, b.Triggers = view.Name, view.Brief, view.Triggers
		b.MachineID, b.Agent, b.Model, b.Effort, b.Workdir = view.MachineID, view.Agent, view.Model, view.Effort, view.Workdir
		b.Offline, b.Services, b.Deliver, b.Limits = view.Offline, view.Services, view.Deliver, view.Limits
		b.Files = view.Files
		b.GroupMemberID = memberID
		if b.State == "enabled" {
			b.NextAt = botTimePointer(nextDue(view.Triggers, tz, now))
		}
	})
	if err != nil {
		if groupChanged {
			_ = a.removeBotMember(ctx, old.Owner, view.Deliver.GroupID, memberID)
		}
		return nil, err
	}
	if groupChanged {
		if err := a.removeBotMember(ctx, old.Owner, old.Deliver.GroupID, old.GroupMemberID); err != nil {
			return nil, err
		}
	}
	a.botChanged(row, "bot.changed")
	if old.Files == wire.BotFilesWrite && (row.Files != wire.BotFilesWrite || row.MachineID != old.MachineID) {
		// 运行取提交后那一行的（提交前刚开跑的也算），电脑仍是改之前那台。
		running := old
		running.ActiveRunID = row.ActiveRunID
		if err := a.stopBotWriteRun(ctx, running); err != nil {
			return nil, err
		}
		if row, err = a.bots.get(ctx, row.Owner, row.BotID); err != nil {
			return nil, err
		}
	}
	return a.botView(ctx, row)
}

func (a *App) botSetState(ctx context.Context, row botRow, resume bool, now time.Time) (any, error) {
	state := "paused"
	if resume {
		state = "enabled"
	}
	row, changed, err := a.bots.setState(ctx, row.Owner, row.BotID, state, now)
	if err != nil {
		return nil, err
	}
	if changed {
		a.botChanged(row, "bot.changed")
	}
	if !resume {
		// 重复暂停也再停一次：上一次可能没停成。
		if err := a.stopBotWriteRun(ctx, row); err != nil {
			return nil, err
		}
		if row, err = a.bots.get(ctx, row.Owner, row.BotID); err != nil {
			return nil, err
		}
	}
	view, err := a.botView(ctx, row)
	return map[string]any{"changed": changed, "bot": view}, err
}

func (a *App) botTry(ctx context.Context, b botRow, key string, now time.Time) (any, error) {
	if len(key) > 116 {
		return nil, botInvalid("idemKey")
	}
	if key == "" {
		key = groupIDWithPrefix("")
	}
	r := botNewRun(now, "try", "try:"+key)
	r, created, err := a.bots.insertRun(ctx, nil, b.Owner, b.BotID, r, a.botMachineOnline(b.Owner, b.MachineID))
	if err != nil {
		return nil, err
	}
	if created {
		a.botRunChanged(r)
		a.wakeBots()
	}
	return map[string]any{"run": r.view(), "limits": b.Limits}, nil
}

func (a *App) botView(ctx context.Context, b botRow) (wire.BotView, error) {
	view := b.BotView
	view.Model, _ = a.readStoredModel(ctx, b.Owner, b.MachineID, b.Agent, view.Model)
	if machine, ok := a.registry.Get(b.MachineID); ok {
		view.AgentCap, _ = botCapFor(machine, b.Agent, b.Files)
		view.MachineOnline = a.botMachineOnline(b.Owner, b.MachineID)
	}
	view.CostReported = view.AgentCap != nil && view.AgentCap.Cost
	view.Running = b.ActiveRunID != ""
	tz, err := a.accountTimezone(ctx, b.Owner)
	if err != nil {
		return view, err
	}
	month, err := a.bots.monthOf(ctx, b.Owner, b.BotID, a.botNow().In(tz).Format("2006-01"))
	if err != nil {
		return view, err
	}
	view.MonthUSDMicros, view.MonthRuns = month.USD, month.Runs
	runs, err := a.bots.listRuns(ctx, b.Owner, b.BotID, botRunCursor{}, 1)
	if err != nil {
		return view, err
	}
	if len(runs) != 0 {
		view.LastRun = &wire.BotRunBrief{RunID: runs[0].RunID, State: runs[0].State, At: runs[0].CreatedAt}
	}
	_, waiting, err := a.botCounts(ctx, b.Owner, b.BotID)
	view.WaitingConfirms = waiting
	return view, err
}

func (a *App) botListRuns(ctx context.Context, b botRow, before string, limit int) (any, error) {
	if limit < 0 || limit > 50 {
		return nil, botInvalid("limit")
	}
	if limit == 0 {
		limit = 50
	}
	var cursor botRunCursor
	if before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(before)
		if err != nil || json.Unmarshal(raw, &cursor) != nil || cursor.At.IsZero() || cursor.ID == "" {
			return nil, botInvalid("before")
		}
	}
	runs, err := a.bots.listRuns(ctx, b.Owner, b.BotID, cursor, limit+1)
	if err != nil {
		return nil, err
	}
	var next string
	if len(runs) > limit {
		runs = runs[:limit]
		last := runs[limit-1]
		next = base64.RawURLEncoding.EncodeToString([]byte(botJSON(botRunCursor{At: last.CreatedAt, ID: last.RunID})))
	}
	items := make([]wire.BotRunView, 0, len(runs))
	for _, run := range runs {
		items = append(items, *run.view())
	}
	return map[string]any{"items": items, "nextBefore": next}, nil
}

func (a *App) botCounts(ctx context.Context, owner, botID string) (int, int, error) {
	if a.bots.db == nil {
		a.bots.mu.Lock()
		defer a.bots.mu.Unlock()
		var runs int
		for _, r := range a.bots.runs {
			if r.Owner == owner && r.BotID == botID {
				runs++
			}
		}
		return runs, 0, nil
	}
	var runs, waiting int
	err := a.bots.db.QueryRowContext(ctx, "SELECT COUNT(*) FROM kite_bot_runs WHERE owner=? AND bot_id=?", owner, botID).Scan(&runs)
	if err != nil || !a.opsEnabled() {
		return runs, waiting, err
	}
	err = a.bots.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_calls AS calls
		JOIN kite_bot_runs AS runs ON calls.session_id=CONCAT(?,runs.run_id) AND calls.member=runs.owner
		WHERE runs.owner=? AND runs.bot_id=? AND calls.status='awaiting_confirmation' AND calls.expires_at_ms>?`, opsBotSessionPrefix, owner, botID, a.botNow().UnixMilli()).Scan(&waiting)
	return runs, waiting, err
}

func (a *App) botRunConfirms(ctx context.Context, owner, runID string) ([]wire.BotConfirmBrief, error) {
	if !a.opsEnabled() || a.opsCalls().db == nil {
		return nil, nil
	}
	rows, err := groupSQLRows(a.opsCalls().db, ctx, func(row rowScanner) (wire.BotConfirmBrief, error) {
		var view wire.BotConfirmBrief
		err := row.Scan(&view.ConfirmID, &view.Risk, &view.Summary, &view.State)
		switch view.State {
		case "awaiting_confirmation", "running":
			view.State = "pending"
		case "succeeded":
			view.State = "done"
		case "denied", "unknown", "stale":
			view.State = "failed"
		}
		return view, err
	}, `SELECT COALESCE(decision.decision_id,calls.id),calls.risk,calls.tool,calls.status FROM ops_calls AS calls
		JOIN ops_call_decisions AS decision ON decision.call_id=calls.id AND decision.approver=?
		WHERE calls.member=? AND calls.session_id=? ORDER BY calls.created_at_ms,calls.id`, owner, owner, opsBotSessionPrefix+runID)
	return rows, err
}

func (a *App) botDelete(ctx context.Context, who botCaller, in botArguments, now time.Time) (any, error) {
	if who.subject == "" {
		return nil, errBotToolNotAllowed
	}
	if raw, ok := ctx.Value(botMCPKey{}).(json.RawMessage); ok {
		return a.requestBotDeleteApproval(ctx, who, in.BotID, raw)
	}
	if in.ConfirmationToken != "" {
		return a.confirmAgentPreviewOnce(ctx, who.subject, in.ConfirmationToken, sessiontools.BotDelete, func(_ string, p agentStartPreview) (any, error) {
			id := p.Args.Ref
			if in.BotID != "" && in.BotID != id {
				return nil, errors.New("invalid_confirmation")
			}
			row, changed, err := a.bots.softDelete(ctx, who.owner, id, now)
			if err != nil {
				return nil, err
			}
			if err := a.stopBotWriteRun(ctx, row); err != nil {
				return nil, err
			}
			if err := a.removeBotMember(ctx, row.Owner, row.Deliver.GroupID, row.GroupMemberID); err != nil {
				return nil, err
			}
			if changed {
				a.botChanged(row, "bot.deleted")
			}
			return map[string]any{"changed": changed, "botId": id}, nil
		})
	}
	row, err := a.bots.get(ctx, who.owner, in.BotID)
	if err != nil {
		return nil, err
	}
	runs, pending, err := a.botCounts(ctx, row.Owner, row.BotID)
	if err != nil {
		return nil, err
	}
	var bytes [24]byte
	if _, err := rand.Read(bytes[:]); err != nil {
		return nil, err
	}
	token := hex.EncodeToString(bytes[:])
	preview := agentStartPreview{Credential: who.subject, Tool: sessiontools.BotDelete, Expires: a.agentAuth.now().Add(5 * time.Minute),
		Args: sessionToolArgs{Ref: row.BotID}}
	if err := a.storeAgentPreview(ctx, digest.SHA256Hex(token), preview); err != nil {
		return nil, errors.New("request_unavailable")
	}
	return map[string]any{"name": row.Name, "runs": runs, "pendingConfirms": pending, "confirmationToken": token}, nil
}

const approvalBotDelete = "bot_delete"

// botMCPKey 带着智能体经工具进来时的原始参数：网页请求没有它，不需要确认卡。
type botMCPKey struct{}

type frozenBotDelete struct {
	BotID    string `json:"botId"`
	Revision uint64 `json:"revision"`
}

func (a *App) requestBotDeleteApproval(ctx context.Context, who botCaller, botID string, raw json.RawMessage) (any, error) {
	caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		caller = agentCredential{ID: "user:" + who.owner, Owner: who.owner}
	}
	input, err := a.consentToolInput(ctx, caller, sessiontools.BotDelete, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, caller, approvalBotDelete, input)
	if err != nil || replay != nil {
		return replay, err
	}
	row, err := a.bots.get(ctx, who.owner, botID)
	if err != nil {
		return nil, err
	}
	runs, pending, err := a.botCounts(ctx, row.Owner, row.BotID)
	if err != nil {
		return nil, err
	}
	frozen := frozenBotDelete{BotID: row.BotID, Revision: row.Rev}
	ap := actionApproval{Kind: approvalBotDelete, Payload: actionApprovalPayload{Kind: approvalBotDelete, Subject: row.Name}}
	preview := map[string]any{"name": row.Name, "runs": runs, "pendingConfirms": pending}
	return a.createConsent(ctx, caller, id, input, ap, frozen, preview, approvalAsk(approvalBotDelete, "", agenttext.P{"name": row.Name}), "")
}

func (a *App) executeBotDeleteApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenBotDelete](ap)
	if err != nil {
		return approvalFailure(err)
	}
	row, changed, err := a.bots.softDelete(ctx, d.Owner, frozen.BotID, time.Now().UTC(), frozen.Revision)
	if errors.Is(err, errBotRevConflict) {
		return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: errBotRevConflict.Error()}
	}
	if err != nil {
		return approvalFailure(err)
	}
	if err := a.stopBotWriteRun(ctx, row); err != nil {
		return approvalFailure(err)
	}
	if err := a.removeBotMember(ctx, row.Owner, row.Deliver.GroupID, row.GroupMemberID); err != nil {
		return approvalFailure(err)
	}
	if changed {
		a.botChanged(row, "bot.deleted")
	}
	return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"botId": frozen.BotID}}
}

func (a *App) reconcileBotDeleteApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenBotDelete](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	row, err := a.bots.get(ctx, d.Owner, frozen.BotID)
	if err != nil && !errors.Is(err, errBotNotFound) {
		return actionApprovalOutcome{}, false
	}
	if row.DeletedAt != nil || errors.Is(err, errBotNotFound) {
		return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"botId": frozen.BotID}}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}

func (a *App) botOptions(ctx context.Context, owner string) (any, error) {
	var machines []map[string]any
	for _, m := range a.registry.List() {
		if !a.ownsMachine(owner, m.ID) {
			continue
		}
		// agents 是能选「只看不改」的；其余（只能改、或两档都不能选）单列，旧网页不受影响。
		agents, others := make([]map[string]any, 0), make([]map[string]any, 0)
		for _, agent := range m.Agents {
			if agent.Caps == nil || (agent.Caps.Automation == nil && (agent.Caps.AutomationWrite == nil || !agent.Installed)) {
				continue
			}
			entry := map[string]any{"agent": agent.Name, "vendor": agent.Vendor}
			if write := agent.Caps.AutomationWrite; write != nil {
				if write.Cap != nil {
					entry["writeCap"] = write.Cap
				} else {
					entry["writeReason"] = write.Reason
				}
				if agent.Caps.Automation == nil {
					entry["readOnlyReason"] = write.ReadOnlyReason
				}
			}
			if agent.Caps.Automation == nil {
				others = append(others, entry)
				continue
			}
			entry["agentCap"] = agent.Caps.Automation
			agents = append(agents, entry)
		}
		machines = append(machines, map[string]any{"machineId": m.ID, "name": a.machineDisplayName(m.ID), "online": m.Online, "agents": agents, "otherAgents": others})
	}
	events := make([]string, 0, len(botEventKinds))
	for event := range botEventKinds {
		events = append(events, event)
	}
	slices.Sort(events)
	var unavailable []string
	zone, err := a.readTimezoneView(ctx, owner)
	timezoneRead := err == nil
	if err != nil {
		zone.Name = time.UTC.String()
		unavailable = append(unavailable, "timezone")
		a.log.Warn("bot options timezone unavailable", zap.Error(err))
	}
	groups, err := a.groupList(ctx, groupCaller{Owner: owner}, groupToolInput{Limit: 50})
	if err != nil {
		groups = []wire.GroupView{}
		unavailable = append(unavailable, "groups")
		a.log.Warn("bot options groups unavailable", zap.Error(err))
	}
	services := make([]map[string]string, 0)
	if a.mcpEnabled() {
		resolver, err := a.resolveMCP(ctx, owner)
		if err != nil {
			unavailable = append(unavailable, "services")
			a.log.Warn("bot options services unavailable", zap.Error(err))
		} else {
			for _, svc := range resolver.services {
				if svc.State != "disabled" {
					services = append(services, map[string]string{"id": svc.ID, "name": svc.Name, "displayName": svc.DisplayName})
				}
			}
		}
	}
	out := map[string]any{"machines": machines, "groups": groups, "events": events, "timezone": zone.Name, "services": services,
		"modelOptions": a.modelOptionsFor(ctx, owner), "effortOptions": a.effortOptionsFor(ctx, owner)}
	// An unread zone says nothing about whether one is stored: false would make clients report theirs.
	if timezoneRead {
		out["timezoneSet"] = zone.Set
	}
	if len(unavailable) != 0 {
		out["unavailable"] = unavailable
	}
	return out, nil
}

func (s *botStore) byIdem(ctx context.Context, owner, key string) (botRow, error) {
	if s.db != nil {
		row, err := scanBot(s.db.QueryRowContext(ctx, "SELECT "+botColumns+" FROM kite_bots WHERE owner=? AND idem_key=?", owner, key))
		if errors.Is(err, sql.ErrNoRows) {
			err = errBotNotFound
		}
		return row, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	for _, row := range s.bots {
		if row.Owner == owner && row.IdemKey == key {
			return row, nil
		}
	}
	return botRow{}, errBotNotFound
}

const approvalBotWrite = "bot_write"

// frozenBotWrite 是确认卡冻结的整份配置。BotID 空 = 新建；Revision 是发卡时的版本。
type frozenBotWrite struct {
	BotID    string       `json:"botId,omitempty"`
	Revision uint64       `json:"revision,omitempty"`
	Config   wire.BotView `json:"config"`
}

// requestBotWriteApproval：智能体要让一个任务能改文件（或改动已经能改的任务），先交给用户决定。
func (a *App) requestBotWriteApproval(ctx context.Context, who botCaller, tool string, raw json.RawMessage, check func() (wire.BotView, error)) (any, error) {
	caller, ok := ctx.Value(sessionToolAgentKey{}).(agentCredential)
	if !ok {
		caller = agentCredential{ID: "user:" + who.owner, Owner: who.owner}
	}
	input, err := a.consentToolInput(ctx, caller, tool, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, caller, approvalBotWrite, input)
	if err != nil || replay != nil {
		return replay, err
	}
	view, err := check()
	if err != nil {
		return nil, err
	}
	// 版本号用 check 核对过的那个：发卡前本人又改过的话，同意时按过期处理。新建时两项都是空的。
	frozen := frozenBotWrite{BotID: view.BotID, Revision: view.Rev, Config: view}
	machine := a.machineDisplayName(view.MachineID)
	variant := "create"
	if tool == sessiontools.BotUpdate {
		variant = "update"
	}
	ap := actionApproval{Kind: approvalBotWrite, Payload: actionApprovalPayload{Kind: approvalBotWrite, Variant: variant, Subject: view.Name, MachineName: machine}}
	preview := map[string]any{"name": view.Name, "machine": machine, "agent": view.Agent, "triggers": view.Triggers, "brief": view.Brief}
	return a.createConsent(ctx, caller, id, input, ap, frozen, preview, approvalAsk(approvalBotWrite, "", agenttext.P{"name": view.Name}), "")
}

func botWriteKey(decisionID string) string { return "bot-write:" + decisionID }

func (a *App) executeBotWriteApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	frozen, err := decodeFrozenApproval[frozenBotWrite](ap)
	if err != nil {
		return approvalFailure(err)
	}
	who, now := botCaller{owner: d.Owner}, a.botNow()
	in := botArguments{BotView: frozen.Config, IdemKey: botWriteKey(d.ID)}
	var out any
	if frozen.BotID == "" {
		out, err = a.botCreate(ctx, who, in, now)
	} else {
		var row botRow
		if row, err = a.bots.get(ctx, d.Owner, frozen.BotID); err == nil {
			in.Rev = frozen.Revision
			out, err = a.botUpdate(ctx, who, row, in, now)
		}
	}
	if errors.Is(err, errBotRevConflict) || errors.Is(err, errBotNotFound) {
		return actionApprovalOutcome{Status: "failed", Code: "preview_stale", Cause: err.Error()}
	}
	if err != nil {
		return approvalFailure(err)
	}
	view, _ := out.(wire.BotView)
	return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"botId": view.BotID}}
}

func (a *App) reconcileBotWriteApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenBotWrite](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	if frozen.BotID == "" {
		if row, err := a.bots.byIdem(ctx, d.Owner, botWriteKey(d.ID)); err == nil {
			return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"botId": row.BotID}}, true
		}
	} else if row, err := a.bots.get(ctx, d.Owner, frozen.BotID); err == nil && row.Rev > frozen.Revision &&
		row.Files == wire.BotFilesWrite && row.Brief == frozen.Config.Brief {
		return actionApprovalOutcome{Status: "applied", Receipt: map[string]string{"botId": row.BotID}}, true
	}
	return actionApprovalOutcome{Status: "unknown", Retryable: true}, true
}
