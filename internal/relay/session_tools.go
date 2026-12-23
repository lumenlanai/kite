package relay

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"slices"
	"sort"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// sessionToolNotice 是 relay 自己的送达路径给一条输入附上的「通知背后的编号」。它不来自 MCP 参数（字段不导出，JSON 解不进来）：
// 智能体不能自称某条输入是云鸢转达的用户答复，真伪只由 relay 的决策送达路径写入（NT I5）。
type sessionToolNotice struct {
	Source string
	Refs   []wire.NoticeRef
}

type sessionToolArgs struct {
	IncludeAutomation bool                `json:"includeAutomation,omitempty"`
	PermissionMode    wire.PermissionMode `json:"permissionMode,omitempty"`
	PreloadTools      []string            `json:"preloadTools,omitempty"`
	ContainerID       string              `json:"containerId,omitempty"`
	Standalone        bool                `json:"standalone,omitempty"`
	dshAutoApproval   bool
	// notice：这条输入作为云鸢通知送出时，它背后的编号；sendSessionToolInput 在交给送达事务之前先落库。
	notice             *sessionToolNotice
	LaneSnapshot       *laneStartSnapshot       `json:"laneSnapshot,omitempty"`
	InitialAttachments []wire.DeliverAttachment `json:"initialAttachments,omitempty"`
	StagedAttachments  []string                 `json:"attachments,omitempty"`
	InitialDeliveryID  string                   `json:"initialDeliveryId,omitempty"`
	WhenBusy           string                   `json:"whenBusy,omitempty"`
	OnQuestion         string                   `json:"onQuestion,omitempty"`
	DeliveryID         string                   `json:"deliveryId,omitempty"`
	WaitTurnEnd        bool                     `json:"waitTurnEnd,omitempty"` // 发送：对方正做着一轮就存进它的暂存列表，一轮结束再送（session_staged_mcp.go）
	// 忙时暂存的几个工具：改哪一条 / 哪几条、基于哪个列表版本、全部删除、只看合并后的样子。
	MessageID     string        `json:"messageId,omitempty"`
	MessageIDs    []string      `json:"messageIds,omitempty"`
	Rev           *uint64       `json:"rev,omitempty"`
	All           bool          `json:"all,omitempty"`
	Preview       bool          `json:"preview,omitempty"`
	SessionID     string        `json:"sessionId"`
	Title         string        `json:"title,omitempty"`
	ActionID      string        `json:"actionId,omitempty"`
	Lines         int           `json:"lines,omitempty"`
	After         string        `json:"after"`
	Query         string        `json:"query,omitempty"`
	Limit         int           `json:"limit"`
	BeforeSeq     int64         `json:"beforeSeq"`
	AfterSeq      int64         `json:"afterSeq,omitempty"`
	AfterSeqSet   bool          `json:"-"` // afterSeq was written: afterSeq=0 reads forward from the start
	AroundSeq     int64         `json:"aroundSeq,omitempty"`
	SubtaskID     string        `json:"subtaskId,omitempty"`
	BodyRef       *string       `json:"bodyRef,omitempty"`
	Offset        *int64        `json:"offset,omitempty"`
	SinceSeq      int64         `json:"sinceSeq,omitempty"`
	MaxFrames     int           `json:"maxFrames"`
	MachineID     string        `json:"machineId"`
	Agent         string        `json:"agent"`
	Workspace     string        `json:"workspace"`
	Path          string        `json:"path,omitempty"` // get_session_file_diff：相对会话工作目录
	Text          string        `json:"text"`
	Key           string        `json:"idempotencyKey"`
	InteractionID string        `json:"interactionId"`
	Kind          string        `json:"kind"`
	Answer        string        `json:"answer"`
	Decision      wire.Decision `json:"decision"`
	// get_session 顺带读这个会话所用智能体账号的额度（见 session_quota_tool.go）。
	IncludeQuota bool `json:"includeQuota,omitempty"`
	RefreshQuota bool `json:"refreshQuota,omitempty"`
	// PTY 会话输入与菜单应答。
	Keys        []string `json:"keys,omitempty"`
	Submit      bool     `json:"submit,omitempty"`
	MenuID      string   `json:"menuId,omitempty"`
	BatchID     string   `json:"batchId,omitempty"`
	OptionIndex *int     `json:"optionIndex,omitempty"`
	// OptionIndexes：多选题要勾选的全部选项编号（answer_session_menu）。
	OptionIndexes []int `json:"optionIndexes,omitempty"`
	// Answers / Discuss：提问卡的作答（answer_session_menu）。Answers 与卡上的 questions 按位对应；Discuss 是放弃这一组、回到对话。
	Answers []wire.ConvAnswerPick `json:"answers,omitempty"`
	Discuss bool                  `json:"discuss,omitempty"`
	// Replaces / Withdraw：DeepSeek 提问卡的再发一次（上一次答复的送达编号）与撤回还没发出的答复（answer_session_menu）。
	Replaces string `json:"replaces,omitempty"`
	Withdraw bool   `json:"withdraw,omitempty"`
	// 申请换权限（permission_ask.go）。
	Mode   wire.PermissionMode `json:"mode,omitempty"`
	When   string              `json:"when,omitempty"`
	Reason string              `json:"reason,omitempty"`
	// 起会话的目的与外部引用（F16）；输入的转达来源（F19）。
	Goal  string             `json:"goal,omitempty"`
	Ref   string             `json:"ref,omitempty"`
	Relay *sessionInputRelay `json:"relay,omitempty"`
	// 派出的会话有动静时是否提醒派发者（默认提醒）。
	NotifyDispatcher *bool `json:"notifyDispatcher,omitempty"`
	// 起会话用的模型（空 = 智能体默认）。必须在 list_action_options 的 modelOptions 里。
	Model string `json:"model,omitempty"`
	// 起会话用的思考深度（空 = 智能体默认）。必须在 list_action_options 的 effortOptions 里这台机器这一家的 companion 清单内。
	Effort string `json:"effort,omitempty"`
	// 对话中途换模型：换模型必须确认；撤销排队中的请求要带它的编号。
	AcknowledgeQualityImpact bool   `json:"acknowledgeQualityImpact,omitempty"`
	RequestID                string `json:"requestId,omitempty"`
	// 派活分档（牵线 H-2）：用户分档表中的稳定 key 或名称；按账号分档补全没写的 agent / model / effort。预览时解析完就清空，确认执行的是解析后的取值。
	Tier         string `json:"tier,omitempty"`
	tierFallback *wire.TierFallback
	// 派出的任务对话挂到代号行动的哪一路（牵线 J3）；只有代号行动此刻的主持能用。
	Lane           string `json:"lane,omitempty"`
	OverrideReason string `json:"overrideReason,omitempty"`
}

// sessionInputRelay 声明这段输入是替用户转达的（send_session_input.relay）。
type sessionInputRelay struct {
	From       string `json:"from"`
	DecisionID string `json:"decisionId,omitempty"`
}

func decodeSessionToolArgs(raw json.RawMessage) (sessionToolArgs, error) {
	var p sessionToolArgs
	d := json.NewDecoder(bytes.NewReader(raw))
	d.DisallowUnknownFields()
	if len(raw) > 400<<10 || d.Decode(&p) != nil || d.Decode(new(any)) != io.EOF || len(p.SessionID) > 160 || len(p.SubtaskID) > 256 || utf8.RuneCountInString(p.InitialDeliveryID) > 160 || utf8.RuneCountInString(p.DeliveryID) > 160 || utf8.RuneCountInString(p.Key) > 160 || len(p.After) > 160 || len(p.Query) > 400 || len(p.MachineID) > 160 || len(p.Agent) > 80 || len(p.Workspace) > 4096 || len(p.Path) > 4096 || utf8.RuneCountInString(p.Text) > 16000 || len(p.Answer) > 16000 || len(p.InteractionID) > 160 || p.BeforeSeq < 0 || p.Limit < 0 || p.MaxFrames < 0 ||
		len(p.Keys) > 32 || len(p.BatchID) > 160 || len(p.MessageID) > 160 || len(p.MessageIDs) > wire.StagedMax || slices.ContainsFunc(p.MessageIDs, func(id string) bool { return id == "" || len(id) > 160 }) || len(p.MenuID) > 160 || p.OptionIndex != nil && (*p.OptionIndex < 0 || *p.OptionIndex > 64) ||
		len(p.RequestID) > 160 || len(p.OverrideReason) > 2000 || len(p.Goal) > 2400 || len(p.Model) > wire.ModelValueMaxLen || len(p.Effort) > 40 || len(p.Tier) > 40 || len(p.Ref) > sessiontools.RefMaxBytes || strings.ContainsAny(p.Ref, "\x00\x1b\r\n") ||
		p.Relay != nil && (p.Relay.From != "user" || len(p.Relay.DecisionID) > 160) {
		return p, fmt.Errorf("invalid_arguments")
	}
	if !atValidIDs(p.StagedAttachments) || len(p.StagedAttachments) > 0 && len(p.InitialAttachments) > 0 {
		return p, fmt.Errorf("invalid_arguments")
	}
	p.Text = strings.ReplaceAll(p.Text, "\r\n", "\n")
	var cursor struct {
		AfterSeq *int64 `json:"afterSeq"`
	}
	p.AfterSeqSet = json.Unmarshal(raw, &cursor) == nil && cursor.AfterSeq != nil
	return p, nil
}

// rejectUnknownReadArgs：只读会话工具只认自己 inputSchema 里的参数名。decodeSessionToolArgs 的结构是各工具共用的，
// 只靠它挡不住「别的工具才有的参数」（list_sessions 带 machineId 曾被静默忽略、拿到全量列表还当成筛过了）。
func rejectUnknownReadArgs(method string, raw json.RawMessage) error {
	allowed, ok := sessiontools.ReadArgKeys(method)
	if !ok {
		return nil
	}
	var args map[string]json.RawMessage
	if len(bytes.TrimSpace(raw)) == 0 || json.Unmarshal(raw, &args) != nil {
		return nil // 空参数 / 非对象交给下面的解码判
	}
	for k := range args {
		if !allowed[k] {
			return fmt.Errorf("invalid_arguments")
		}
	}
	return nil
}

func (a *App) sessionToolRead(ctx context.Context, owner, method string, raw json.RawMessage) (any, error) {
	if method == sessiontools.RunCommand {
		return a.sessionCommandTool(ctx, owner, raw)
	}
	if method == sessiontools.ReadConversationFile {
		return a.readConversationFile(ctx, owner, raw)
	}
	if err := rejectUnknownReadArgs(method, raw); err != nil {
		return nil, err
	}
	p, err := decodeSessionToolArgs(raw)
	if err != nil {
		return nil, err
	}
	// 历史工具不依赖「会话还在内存里」：它们的范围是已结束的会话与归档记录。
	switch method {
	case sessiontools.ListHistory:
		return a.historyToolList(ctx, owner, p)
	case sessiontools.SearchHistory:
		return a.historyToolSearch(ctx, owner, p)
	case sessiontools.ReadConversation:
		if p.BodyRef != nil || p.Offset != nil {
			var args map[string]json.RawMessage
			if p.BodyRef == nil || !validConvBlobID(*p.BodyRef) || json.Unmarshal(raw, &args) != nil {
				return nil, errConvBlobInvalid
			}
			for _, field := range []string{"beforeSeq", "afterSeq", "aroundSeq", "subtaskId"} {
				if _, present := args[field]; present {
					return nil, errConvBlobInvalid
				}
			}
			var offset int64
			if p.Offset != nil {
				offset = *p.Offset
			}
			return a.readConvBody(ctx, owner, p.SessionID, *p.BodyRef, offset, convBlobPageBytes)
		}
		return a.navToolRead(ctx, owner, p)
	case sessiontools.ListConversationUtterances:
		return a.navToolOutline(ctx, owner, p)
	}
	if method == sessiontools.List {
		list := botVisibleSessions(a.sessionsForActor(owner), p.IncludeAutomation)
		if p.MachineID != "" || p.ActionID != "" {
			onMachine := make([]Session, 0, len(list))
			for _, s := range list {
				if (p.MachineID == "" || s.MachineID == p.MachineID) && (p.ActionID == "" || s.TaskID == p.ActionID || s.ActionProjectID == p.ActionID) {
					onMachine = append(onMachine, s)
				}
			}
			list = onMachine
		}
		limit := p.Limit
		if limit == 0 || limit > 100 {
			limit = 100
		}
		source := "relay_session_store"
		if p.ActionID != "" && a.archivedSessionVisibleTo(ctx, owner, Session{TaskID: p.ActionID}) {
			archived, err := a.archivedSessionPage(ctx, p, limit+1)
			if err != nil {
				return nil, errors.New(wire.HistoryErrUnavailable)
			}
			if len(archived) > 0 {
				list = append(list, archived...)
				source = "relay_session_store+archived"
			}
		}
		sort.Slice(list, func(i, j int) bool {
			if list[i].ID == list[j].ID {
				return list[i].ArchivedAt != nil && list[j].ArchivedAt == nil
			}
			return list[i].ID < list[j].ID
		})
		out := []Session{}
		next := ""
		for _, s := range list {
			if s.ID <= p.After || len(out) > 0 && out[len(out)-1].ID == s.ID {
				continue
			}
			if len(out) == limit {
				next = out[len(out)-1].ID
				break
			}
			out = append(out, s)
		}
		views := a.sessionToolViews(owner, out)
		for i := range views {
			if current := views[i].RuntimeOptions; current != nil && current.Choices != nil {
				options := *current
				options.Choices = nil
				views[i].RuntimeOptions = &options
			}
			if out[i].ArchivedAt != nil {
				continue
			}
			r, err := a.modelStopView(ctx, out[i])
			if err != nil {
				return nil, err
			}
			if r != nil && r.Class != "" {
				stop := map[string]string{"class": r.Class, "code": r.Code}
				if r.ResumeAt != "" {
					stop["resumeAt"] = r.ResumeAt
				}
				if r.RecoveredAt != "" {
					stop["recoveredAt"] = r.RecoveredAt
				}
				views[i].ModelStop = stop
			}
		}
		return map[string]any{"sessions": views, "nextCursor": next, "source": source}, nil
	}
	s, ok := a.sessions.Get(p.SessionID)
	if !ok && (method == sessiontools.Content || method == sessiontools.Get) {
		if archived, visible := a.visibleArchivedSession(ctx, owner, p.SessionID); visible {
			if method == sessiontools.Content {
				return a.archivedSessionContent(ctx, owner, archived, p)
			}
			return a.archivedSessionGet(ctx, owner, archived), nil
		}
	}
	if !ok || !a.sessionAccessibleTo(owner, p.SessionID) {
		return nil, fmt.Errorf("not_found")
	}
	switch method {
	case sessiontools.Screen:
		return a.readSessionScreen(ctx, owner, s, p.Lines)
	case sessiontools.ListStaged:
		return a.readStagedList(ctx, s)
	case sessiontools.Changes:
		return a.readSessionChanges(ctx, owner, s.ID)
	case sessiontools.FileDiff:
		return a.readSessionFileDiff(ctx, owner, s.ID, p.Path)
	case sessiontools.Get:
		view := a.sessionToolViewOf(s, a.sessionPendingIndexFor(owner))
		if queue, ok := a.sessionNativeQueues.Load(s.ID); ok {
			value := queue.(wire.ConvQueue)
			view.NativeQueue = &value
		}
		out := map[string]any{"session": view, "source": "relay_session_store", "observedAt": time.Now().UTC(), "summary": map[string]any{"available": false, "reason": "no_stored_session_summary"}}
		if s.Phase == wire.PhasePreparing {
			out["state"] = "starting"
			out["startingSince"] = s.StartedAt.UTC()
			out["waitedSeconds"] = max(int64(0), int64(a.deliveries.timeNow().Sub(s.StartedAt)/time.Second))
			out["machineOnline"] = a.hub.DaemonOnline(s.MachineID)
		}
		if s.EndedAt != nil {
			if initial, err := a.deliveries.initialForSession(ctx, s.ID); err == nil && initial.State == "failed" {
				switch initial.Reason {
				case "agent_exited", "start_failed", "session_ended":
					out["deliveryFailure"] = map[string]string{"reason": initial.Reason}
				}
			}
		}
		if shapes := a.sessions.ConvDiagnostics(s.ID); len(shapes) > 0 {
			type diagnostic struct {
				RecordType string `json:"recordType"`
				Field      string `json:"field,omitempty"`
				Fatal      bool   `json:"fatal,omitempty"`
				Count      int    `json:"count,omitempty"`
				Vendor     string `json:"vendor"`
				Version    string `json:"version"`
			}
			diagnostics := make([]diagnostic, 0, len(shapes))
			for _, c := range shapes {
				diagnostics = append(diagnostics, diagnostic{
					RecordType: c.RecordType, Field: c.Field, Fatal: c.Fatal, Count: c.Count,
					Vendor: c.Vendor, Version: c.Version,
				})
			}
			out["conversationDiagnostics"] = diagnostics
		}
		if permission := a.permissionToolView(owner, s); permission != nil {
			out["permission"] = permission
		}
		// 顶层再给一次（与网页会话快照同源）：MCP 读「深度到底是不是所选那一档」「云鸢工具接上没有」
		// 时不必钻进 session 对象，也不会把内部字段当成事实。
		if view.EffortState != "" {
			out["effortState"] = view.EffortState
		}
		if view.EffortEffective != "" {
			out["effortEffective"] = view.EffortEffective
		}
		if current := view.RuntimeOptions; current != nil {
			if current.Permission != "" {
				out["permissionMode"] = current.Permission
			}
			if current.PermissionSource != "" {
				out["permissionSource"] = current.PermissionSource
			}
		}
		if view.ToolsAttached != nil {
			out["toolsAttached"] = *view.ToolsAttached
		}
		if len(view.MCPState) > 0 {
			out["mcpState"] = view.MCPState
		}
		recent, err := a.deliveries.recent(ctx, owner, s.ID, p.DeliveryID)
		if err != nil {
			return nil, err
		}
		for i := range recent {
			recent[i].QueuedUntil = a.queuedUntilOf(recent[i].queuedDelivery, s)
		}
		out["recentDeliveries"] = recent
		if modelStop, err := a.modelStopView(ctx, s); err != nil {
			return nil, err
		} else if modelStop != nil {
			out["modelStop"] = modelStop
		}
		if p.IncludeQuota || p.RefreshQuota {
			out["agentQuota"] = a.sessionToolQuota(ctx, owner, s, p.RefreshQuota)
		}
		return out, nil
	case sessiontools.Pending:
		items := []any{}
		for _, v := range a.approvals.Pending() {
			if v.Req.SessionID == s.ID && a.ownsMachine(owner, v.MachineID) {
				items = append(items, map[string]any{"kind": "permission", "id": v.Req.ReqID, "request": v})
			}
		}
		for _, v := range a.reviews.Pending() {
			if v.Req.SessionID == s.ID && a.ownsMachine(owner, v.MachineID) {
				items = append(items, map[string]any{"kind": "review", "id": v.Req.ReqID, "request": v})
			}
		}
		projected, err := a.persistedQuestionInteractions(s.ID)
		if err != nil {
			return nil, err
		}
		items = append(items, projected...)
		if len(projected) == 0 {
			if q, ok := a.currentSessionQuestions(s.ID); ok && q.Card != nil {
				if _, exists := a.persistedQuestionItem(s.ID, q.Card.WaitID); !exists {
					items = append(items, map[string]any{"kind": "question", "waitId": q.Card.WaitID, "questions": q.Questions, "answerable": q.Card.Answerable, "batchId": q.BatchID})
				}
			} else if s.Blocked && s.TUI {
				items = append(items, map[string]any{"kind": "native_tui", "supported": false, "code": "native_input_requires_user", "sessionId": s.ID})
			}
		}
		dshComplete := true
		return map[string]any{"interactions": items, "sessionId": s.ID, "source": "relay_pending_stores", "complete": dshComplete && (!s.Blocked || len(items) > 0)}, nil
	case sessiontools.Content:
		page, _, ok := a.buildHistoryWindow(wire.SessionHistoryWindowRequest{SessionID: s.ID, BeforeSeq: p.BeforeSeq, MaxFrames: p.MaxFrames})
		if !ok {
			return nil, fmt.Errorf("history_unavailable")
		}
		recent, err := a.deliveries.recent(ctx, owner, s.ID, "")
		if err != nil {
			return nil, err
		}
		out := map[string]any{"history": page, "recentDeliveries": recent, "source": "relay_history", "throughSeq": page.NewestSeq, "complete": !s.Running && !s.TUI && p.BeforeSeq == 0 && page.OldestSeq == 1 && !page.HasOlder && page.OmittedOversize == 0 && len(page.StateOmitted) == 0, "summary": nil}
		if s.TUI && p.BeforeSeq == 0 {
			snapshot, err := a.readSessionToolSnapshot(ctx, s)
			out["complete"] = false // visible screen + bounded scrollback, never a complete transcript
			if err != nil {
				out["snapshotUnavailable"] = err.Error()
			} else if data, e := base64.StdEncoding.DecodeString(snapshot.DataB64); e == nil && len(data) <= 1<<20 {
				text, hint := sessionScreenText(s.Vendor, data)
				terminal := map[string]any{"source": "daemon_terminal_snapshot", "text": text, "throughSeq": snapshot.LastSeq, "complete": false, "cols": snapshot.Cols, "rows": snapshot.Rows}
				if hint != "" {
					terminal["inputHint"] = hint
				}
				out["terminal"] = terminal
			} else {
				out["snapshotUnavailable"] = "snapshot_invalid_or_oversize"
			}
			if conv, code := a.readSessionToolConversation(ctx, owner, s); code != "" {
				out["conversationUnavailable"] = code
			} else {
				out["conversation"] = conv
			}
		}
		return out, nil
	}
	return nil, fmt.Errorf("unknown_tool")
}

type sessionSnapshotWait struct {
	machine, session string
	result           chan wire.TermSnapshotResponse
	quiet            bool // 云鸢自己读（补报）：回包不往网页重放
}

func (a *App) readSessionToolSnapshot(ctx context.Context, s Session) (wire.TermSnapshotResponse, error) {
	if wire.IsTerminalKind(s.Kind) {
		return wire.TermSnapshotResponse{}, errors.New("shell_requires_user")
	}
	return a.readSessionSnapshot(ctx, s, false)
}

// readSessionSnapshotQuietly 与 readSessionToolSnapshot 相同，但回包只给调用方、不往网页重放（补报读输出序号）。
func (a *App) readSessionSnapshotQuietly(ctx context.Context, s Session) (wire.TermSnapshotResponse, error) {
	return a.readSessionSnapshot(ctx, s, true)
}

func (a *App) readSessionSnapshot(ctx context.Context, s Session, quiet bool) (wire.TermSnapshotResponse, error) {
	if !s.Running || s.SuspendedAt != nil {
		if data, seq, ok := a.sessions.TermSnapshotOf(s.ID); ok {
			return wire.TermSnapshotResponse{SessionID: s.ID, DataB64: data, LastSeq: seq}, nil
		}
		return wire.TermSnapshotResponse{}, fmt.Errorf("snapshot_unavailable")
	}
	id := uuid.NewString()
	w := sessionSnapshotWait{s.MachineID, s.ID, make(chan wire.TermSnapshotResponse, 1), quiet}
	a.sessionSnapshotWaits.Store(id, w)
	defer a.sessionSnapshotWaits.Delete(id)
	f, _ := wire.NewFrame(wire.TypeTermSnapshotReq, wire.TermSnapshotRequest{SessionID: s.ID})
	if !a.hub.SendToDaemon(s.MachineID, f) {
		return wire.TermSnapshotResponse{}, fmt.Errorf("machine_offline")
	}
	timer := time.NewTimer(3 * time.Second)
	defer timer.Stop()
	select {
	case v := <-w.result:
		return v, nil
	case <-ctx.Done():
		return wire.TermSnapshotResponse{}, ctx.Err()
	case <-timer.C:
		return wire.TermSnapshotResponse{}, fmt.Errorf("snapshot_timeout")
	}
}

// finishSessionToolSnapshot 把回包交给在等它的调用；返回 true 表示等它的只有云鸢自己的静默读取
// （这份回包不必再往网页重放）。没有任何等待方时返回 false，照常直播。
func (a *App) finishSessionToolSnapshot(machine string, v wire.TermSnapshotResponse) bool {
	matched, quietOnly := false, true
	a.sessionSnapshotWaits.Range(func(_, value any) bool {
		w := value.(sessionSnapshotWait)
		if w.machine == machine && w.session == v.SessionID {
			matched = true
			quietOnly = quietOnly && w.quiet
			select {
			case w.result <- v:
			default:
			}
		}
		return true
	})
	return matched && quietOnly
}

// Writes are exposed only on the authenticated user MCP endpoint, never through
// ActionToolRequest / the agent's local MCP. The journal claims BEFORE dispatch.
func (a *App) sessionToolWrite(ctx context.Context, owner, method string, raw json.RawMessage) (any, error) {
	p, err := decodeSessionToolArgs(raw)
	if err != nil {
		return nil, err
	}
	if method == sessiontools.Withdraw || method == sessiontools.Rename || method == sessiontools.RequestPermissionSwitch {
		return a.executeSessionToolWrite(ctx, owner, method, p)
	}
	if method == sessiontools.SendQueuedNow {
		var args map[string]json.RawMessage
		if json.Unmarshal(raw, &args) != nil {
			return nil, fmt.Errorf("invalid_arguments")
		}
		for key := range args {
			if key != "sessionId" && key != "idempotencyKey" {
				return nil, fmt.Errorf("invalid_arguments")
			}
		}
		// 与网页气泡上的「强制送达」共用同一个操作。
		return a.forceQueuedNow(ctx, owner, p.SessionID, p.Key)
	}
	if strings.TrimSpace(p.Key) == "" {
		return nil, fmt.Errorf("idempotency_key_required")
	}
	journalArgs := p
	if method == sessiontools.Send || method == sessiontools.Input && p.Text != "" && p.Submit && len(p.Keys) == 0 && p.BatchID == "" {
		// Scope the outer command receipt to the same authenticated caller as deliveryId.
		journalArgs.Key = sessionCommandID(owner, p.Key+"\x00"+sessionToolCredentialSuffix(ctx))
	}
	return a.sessionCommands.run(ctx, owner, method, journalArgs, func() (any, error) { return a.executeSessionToolWrite(ctx, owner, method, p) })
}
func (a *App) executeSessionToolWrite(ctx context.Context, owner, method string, p sessionToolArgs) (any, error) {
	if out, handled, err := a.executeSessionControl(ctx, owner, method, p); handled {
		return out, err
	}
	if method == sessiontools.Start {
		var err error
		ctx, err = a.resolveContainerMachineStart(ctx, owner, &p)
		if err != nil {
			return nil, beforeToolEffect(err)
		}
		if p.ContainerID != "" {
			var pending bool
			var err error
			p, pending, err = a.containerToolStart(ctx, owner, p)
			if err != nil {
				return nil, err
			}
			if pending {
				out := containerStartingResult(p.ContainerID, "mcp_"+sessionCommandID(owner, p.Key))
				fallback := p.tierFallback
				if carried, ok := dispatchEffectiveOf(ctx); fallback == nil && ok {
					fallback = carried.TierFallback
				}
				if fallback != nil {
					out["tierFallback"] = fallback
				}
				return out, nil
			}
		}
		if member, ok := ctx.Value(ext.ContainerMemberContextKey{}).(*ext.ContainerMemberStart); ok {
			if _, err := a.liveOwnedTask(ctx, owner, member.TaskID); err != nil {
				return nil, err
			}
			if err := a.actionGrants.bindReservationMachine(ctx, member.SessionID, member.Attempt, p.MachineID); err != nil {
				return nil, err
			}
		}
		if p.MachineID == "" || strings.TrimSpace(p.Workspace) == "" || !a.ownsMachine(owner, p.MachineID) {
			return nil, beforeToolEffect(fmt.Errorf("not_found"))
		}
		var onlineErr error
		ctx, onlineErr = a.checkStartOnline(ctx, p.MachineID)
		if onlineErr != nil {
			return nil, onlineErr
		}
		// 派活分档：用户通道同样先按分档补全 agent / model / effort（预览通道在预览时已补过，这里 Tier 为空、原样通过）。
		eff := dispatchEffective{Agent: p.Agent, Model: p.Model, Effort: p.Effort, Source: dispatchSourceExplicit}
		if !dispatchResolved(ctx) {
			resolved, err := a.resolveDispatch(ctx, owner, p.MachineID, dispatchRequest{Tier: p.Tier, Agent: p.Agent, Model: p.Model, Effort: p.Effort})
			if err != nil {
				return nil, err
			}
			eff = resolved
			p.Agent, p.Model, p.Effort, p.Tier = eff.Agent, eff.Model, eff.Effort, ""
		} else if carried, ok := dispatchEffectiveOf(ctx); ok {
			// 凭票执行：取值就是预览时定下的那一份，来由也沿用（tier 不会因为确认而变成 explicit）。
			eff = carried
		}
		if p.tierFallback != nil {
			eff.TierFallback = p.tierFallback
		}
		modelOrigin, modelTier := dispatchOriginOf(eff)
		if p.Agent == "" {
			return nil, beforeToolEffect(fmt.Errorf("not_found"))
		}
		machine, found := a.registry.Get(p.MachineID)
		if !found || !machineHasInstalledAgent(machine, p.Agent) {
			return nil, beforeToolEffect(fmt.Errorf("agent_unavailable"))
		}
		if strings.ContainsAny(p.Text, "\x1b\x00") {
			return nil, beforeToolEffect(fmt.Errorf("invalid_text"))
		}
		// 模型：不在这台机器这一家的可选清单里 → 拒绝（不静默改成默认）；预览时判过一次，这里是执行时的权威再判。
		if err := a.requireAgentReadiness(ctx, p.MachineID, p.Agent); err != nil {
			return nil, err
		}
		if code := a.checkSessionModel(ctx, p.MachineID, p.Agent, p.Model); code != "" {
			return nil, modelRejection(code)
		}
		// 深度同一口径：不在 companion 可选清单里 → 拒绝，不悄悄改成默认。
		if err := a.checkSessionEffort(ctx, p.MachineID, p.Agent, p.Model, p.Effort); err != nil {
			return nil, err
		}
		// 设备用途（· S2-14）：环境机 / 生产机不开新会话。预览之后用途才被改的，在任何产品状态
		// （自动建的行动、提醒偏好、派发归属）落下之前就拒绝；最终下发时同一把锁里还会复核一次。
		if code, _ := a.denyMachinePurpose(owner, p.MachineID); code != "" {
			return nil, fmt.Errorf("%s", code)
		}
		// F16：派发归属在派发前登记（daemon 回 session.started 可能比这里往下走得还快）。
		// 派发者按调用身份由 relay 记，调用方自报的不作数；目的与外部引用原样（收成一行、截断）。
		bySession, byCredential := dispatcherFromContext(ctx)
		plannedID := sessionCommandSessionID(owner, p.Key)
		// lane（牵线 J3）：派发前先核（不是代号行动的主持就拒，不顺手建出别的行动）。
		lane, laneTask := strings.TrimSpace(p.Lane), ""
		if lane != "" {
			var laneErr error
			if laneTask, laneErr = a.laneTaskFor(owner, bySession, lane); laneErr != nil {
				return nil, laneErr
			}
		}
		// 会话里的智能体派出任务对话：派发者第一次派活时自动升为一个陪同行动的主对话，
		// 派出去的对话进这个任务（派发者本身已在任务里就沿用那个任务）。
		taskID, taskRole := "", ""
		if member, ok := ctx.Value(ext.ContainerMemberContextKey{}).(*ext.ContainerMemberStart); ok {
			taskID, taskRole = member.TaskID, taskRoleMember
			lane, bySession = member.Lane, member.Host
		} else if bySession != "" && !p.Standalone {
			var taskErr error
			taskID, taskErr = a.ensureDispatchTask(ctx, owner, bySession)
			if taskErr != nil {
				a.log.Warn("dispatch task persistence failed", zap.Error(taskErr))
				return nil, fmt.Errorf("persistence_unavailable")
			}
			if taskID != "" {
				taskRole = taskRoleMember
			}
		}
		a.sessions.NoteDispatch(plannedID, sessionDispatch{
			BySession: bySession, ByCredential: byCredential, Ref: strings.TrimSpace(p.Ref), Goal: cleanGoal(p.Goal),
			TaskID: taskID, TaskRole: taskRole, TaskLane: lane,
		})
		notifyOff := p.NotifyDispatcher != nil && !*p.NotifyDispatcher && (bySession != "" || byCredential != "")
		if notifyOff {
			if err := a.dispatchNotify.set(ctx, owner, plannedID, false); err != nil {
				a.sessions.ForgetDispatch(plannedID)
				return nil, fmt.Errorf("request_unavailable")
			}
		}
		// 派分路时送给成员的开工提示：对话页里画成「分路开工」，不是用户本人写的话。
		promptClass := ""
		if lane != "" && p.Text != "" {
			promptClass = wire.ConvClassDispatch
		}
		var appliedPermission wire.PermissionMode
		sid, code, err := a.startUserToolSession(owner, p.MachineID, p.Agent, p.Workspace, strings.TrimSpace(p.Effort), strings.TrimSpace(p.Model), p.Text, p.Key, sessionToolCredentialSuffix(ctx), promptClass, initialStartOptions{PermissionMode: p.PermissionMode, AppliedPermission: &appliedPermission, PreloadTools: p.PreloadTools, ContainerID: p.ContainerID, DeliveryID: p.InitialDeliveryID, Attachments: p.InitialAttachments, StagedAttachments: p.StagedAttachments, Origin: originFor(ctx, "mcp", nil), DSHAutoApproval: p.dshAutoApproval, ModelOrigin: modelOrigin, ModelTier: modelTier})
		if err != nil || code != "" {
			a.sessions.ForgetDispatch(plannedID)
			if isMachinePurposeCode(code) && notifyOff {
				// 最终准入时用途被收紧：提醒偏好恢复默认，拒绝不留半截。派发登记上面已清；
				// 自动建的行动不撤回——它有主对话、没成员，和用户自己新建的一样正常，之后的派发会复用它。
				_ = a.dispatchNotify.set(ctx, owner, plannedID, true)
			}
			if err != nil {
				return nil, err
			}
			return nil, a.sessionStartRejection(owner, p.MachineID, p.Agent, p.Workspace, code)
		}
		waitCtx, cancel := context.WithTimeout(ctx, 8*time.Second)
		defer cancel()
		// 回执说的是快照，不是请求值：指定了模型 / 深度时，等到会话首登记且快照有值再回。
		needSnapshot := strings.TrimSpace(p.Model) != "" || strings.TrimSpace(p.Effort) != ""
		observed, observedFound, _ := a.waitSessionSB(waitCtx, sid, func(sess Session, found bool) bool {
			if !found || sess.Phase == wire.PhasePreparing {
				return false
			}
			return !sess.Running || !needSnapshot || sessionModelViewOf(sess).State == "known"
		})
		if observedFound && observed.Phase != wire.PhasePreparing {
			s := observed
			if s.PermissionMode != "" {
				appliedPermission = wire.PermissionMode(s.PermissionMode)
			}
			if !s.Running {
				out := map[string]any{"status": "ended", "sessionId": sid, "actionId": s.TaskID, "running": false}
				a.putSessionPermissionReceipt(out, p.MachineID, p.Agent, appliedPermission)
				if eff.TierFallback != nil {
					out["tierFallback"] = eff.TierFallback
				}
				if p.Standalone {
					out["standalone"] = true
				}
				if p.Text != "" || len(p.InitialAttachments) > 0 || len(p.StagedAttachments) > 0 {
					out["initialDeliveryId"] = initialDeliveryID(p.InitialDeliveryID, sid)
				}
				return out, nil
			}
			out := map[string]any{"status": "started", "sessionId": sid, "actionId": s.TaskID, "running": s.Running}
			a.putSessionPermissionReceipt(out, p.MachineID, p.Agent, appliedPermission)
			if eff.TierFallback != nil {
				out["tierFallback"] = eff.TierFallback
			}
			if p.Standalone {
				out["standalone"] = true
			}
			if p.Text != "" || len(p.InitialAttachments) > 0 || len(p.StagedAttachments) > 0 {
				out["initialDeliveryId"] = initialDeliveryID(p.InitialDeliveryID, sid)
			}
			if lane != "" {
				unlock := a.lockSessionLifecycle(sid)
				row, found, err := a.dossier.GetLane(ctx, owner, laneTask, lane)
				unlock()
				attached := err == nil && found && row.SessionID == sid && s.TaskID == laneTask && s.TaskLane == lane
				out["laneAttached"] = attached
				if attached {
					out["lane"] = lane
				}
			}
			putSessionModelReceipt(out, s, p.Model, p.Effort)
			return a.withMachineUpdateNotice(out, p.MachineID), nil
		}
		out := map[string]any{"status": "dispatch_unconfirmed", "sessionId": sid}
		if lane != "" {
			out["lane"] = lane
		}
		a.putSessionPermissionReceipt(out, p.MachineID, p.Agent, appliedPermission)
		if eff.TierFallback != nil {
			out["tierFallback"] = eff.TierFallback
		}
		if p.Standalone {
			out["standalone"] = true
		}
		if p.Text != "" || len(p.InitialAttachments) > 0 || len(p.StagedAttachments) > 0 {
			out["initialDeliveryId"] = initialDeliveryID(p.InitialDeliveryID, sid)
		}
		// 快照还没到：如实说「待确认」，不回 false。
		if s, ok := a.sessions.Get(sid); ok {
			putSessionModelReceipt(out, s, p.Model, p.Effort)
		} else if strings.TrimSpace(p.Model) != "" {
			out["modelState"] = "pending"
		}
		return a.withMachineUpdateNotice(out, p.MachineID), nil

	}
	s, ok := a.sessions.Get(p.SessionID)
	if !ok || !a.ownsMachine(owner, s.MachineID) || !a.sessionAccessibleTo(owner, s.ID) {
		return nil, beforeToolEffect(fmt.Errorf("not_found"))
	}
	if method == sessiontools.Withdraw {
		return a.withdrawSessionDelivery(ctx, owner, s.ID, p.DeliveryID)
	}
	if sessiontools.IsStagedWrite(method) {
		return a.executeStagedTool(ctx, owner, s, method, p)
	}
	if !a.toolTargetRunning(method, s, p) || !a.hub.DaemonOnline(s.MachineID) {
		return nil, beforeToolEffect(fmt.Errorf("session_unavailable"))
	}
	if !a.activeSessionExecutionAllowed(owner, s.ID, "session.mcp") || !a.allowSessionInput(owner, s.MachineID, "") {
		return nil, beforeToolEffect(fmt.Errorf("execution_denied"))
	}
	switch method {
	case sessiontools.Send:
		explicitInterject := p.WhenBusy == "interject"
		if p.WhenBusy == "" {
			sender, _ := dispatcherFromContext(ctx)
			p.WhenBusy = a.defaultWhenBusy(ctx, sender, s)
		}
		if wire.IsTerminalKind(s.Kind) {
			return nil, beforeToolEffect(hintedError{code: "native_input_requires_user", hint: hintSendShell})
		}
		if acceptsDelivery(s) || a.startHeld(s) {
			if !a.memberControlAllowed(ctx, s) {
				return nil, beforeToolEffect(fmt.Errorf("not_dispatcher"))
			}
			// 正文里的占位指向的电脑必须是本账号看得见的：写入前拒绝，什么都不记。
			if wire.HasMentionToken(p.Text) && a.checkMentionTokens(owner, p.Text) != nil {
				return nil, beforeToolEffect(fmt.Errorf("invalid_arguments"))
			}
			id := p.DeliveryID
			if id == "" {
				id = sessionCommandID(owner, p.Key+"\x00"+sessionToolCredentialSuffix(ctx))
			}
			if p.WaitTurnEnd || (p.WhenBusy == "queue" && s.Vendor != "codex") || (!explicitInterject && a.updateWindowHolds(s).id != "") {
				if out, handled, err := a.mcpStageForTurnEnd(ctx, owner, s, id, p.Text, "mcp", explicitInterject); handled {
					return out, err
				}
			}
			d, err := a.queueSessionDelivery(ctx, owner, s.ID, id, p.Text, "mcp", nil, deliveryOpts{ExpandMentions: true, OnQuestion: p.OnQuestion, WhenBusy: p.WhenBusy})
			if err != nil {
				return d, err
			}
			d = a.awaitDeliveryReceipt(ctx, d)
			return a.withQuestionRef(sessionDeliveryReceipt{sessionDelivery: d, Receipt: receiptOf(d), QueuedUntil: a.queuedUntilOf(d, s)}), nil
		}
		if strings.TrimSpace(p.Text) == "" || strings.ContainsAny(p.Text, "\x00\x1b") {
			return nil, fmt.Errorf("invalid_text")
		}
		a.noteUserTouchedSession(s.ID) // 用户（经智能体）给这个会话发了消息：与网页发提示同样算接手
		boundary, ok := a.prepareTurnStarted(s.ID)
		if !ok {
			return nil, fmt.Errorf("persistence_unavailable")
		}
		f, err := wire.NewFrame(wire.TypeSessionPrompt, wire.SessionPrompt{SessionID: s.ID, Text: p.Text, Generation: boundary.Generation})
		if err != nil {
			a.cancelTurnStarted(boundary)
			return nil, err
		}
		if !a.hub.SendToDaemon(s.MachineID, f) {
			a.cancelTurnStarted(boundary)
			return nil, fmt.Errorf("machine_offline")
		}
		a.audit.Log(AuditEntry{Kind: AuditSessionPrompt, Actor: owner, MachineID: s.MachineID, SessionID: s.ID, Result: "queued", Detail: "source=session_mcp"})
		return map[string]any{"status": "queued", "sessionId": s.ID, "generation": boundary.Generation, "executionConfirmed": false}, nil
	case sessiontools.Reply:
		var f wire.Frame
		switch p.Kind {
		case "permission":
			v, found := a.approvals.Peek(p.InteractionID)
			if !found || v.Req.SessionID != s.ID || v.MachineID != s.MachineID {
				return nil, beforeToolEffect(fmt.Errorf("interaction_not_pending"))
			}
			if p.Decision != wire.DecisionAllowOnce && p.Decision != wire.DecisionDenyOnce {
				return nil, beforeToolEffect(fmt.Errorf("invalid_decision"))
			}
			if s.TUI {
				return nil, beforeToolEffect(hintedError{code: "native_input_requires_user", hint: hintReplyUseMenu})
			}
			f, _ = wire.NewFrame(wire.TypePermissionResp, wire.PermissionResponse{ReqID: p.InteractionID, Decision: p.Decision})
		case "review":
			v, found := a.reviews.Peek(p.InteractionID)
			if !found || v.Req.SessionID != s.ID || v.MachineID != s.MachineID {
				return nil, beforeToolEffect(fmt.Errorf("interaction_not_pending"))
			}
			if strings.TrimSpace(p.Answer) == "" {
				return nil, beforeToolEffect(fmt.Errorf("answer_required"))
			}
			f, _ = wire.NewFrame(wire.TypeReviewResponse, wire.ReviewAnswer{ReqID: p.InteractionID, Answer: p.Answer})
		default:
			return nil, beforeToolEffect(fmt.Errorf("unsupported_interaction"))
		}
		resolved := false
		if p.Kind == "permission" {
			var resolveErr error
			resolved, resolveErr = a.resolveSessionPermission(owner, f)
			if resolveErr != nil {
				return nil, fmt.Errorf("approval_resolution_save_failed")
			}
		} else {
			resolved = a.resolveSessionReview(owner, f, decisionViaAgent)
		}
		if !resolved {
			return nil, fmt.Errorf("interaction_not_pending")
		}

		return map[string]any{"status": "resolved", "interactionId": p.InteractionID, "executionConfirmed": false}, nil
	}
	return nil, fmt.Errorf("unknown_tool")
}

type startOnlineCheckedKey struct{}

// Called inside the journal, before member reservations. The downstream start
// reuses this fact instead of performing a second identical offline preflight.
func (a *App) checkStartOnline(ctx context.Context, machine string) (context.Context, error) {
	if checked, ok := ctx.Value(startOnlineCheckedKey{}).(string); ok && checked == machine {
		return ctx, nil
	}
	if !a.hub.DaemonOnline(machine) {
		return ctx, beforeToolEffect(errors.New("machine.offline"))
	}
	return context.WithValue(ctx, startOnlineCheckedKey{}, machine), nil
}

func containerStartingResult(id, request string) map[string]any {
	return map[string]any{"containerStarting": true, "containerId": id, "requestId": request}
}
