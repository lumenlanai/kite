package daemon

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/secretguard"
	"github.com/lumenlanai/kite/wire"
)

// DSH 的两份落盘：
//
//   - dsh-records/<sid>.jsonl：白名单记录正文（已过秘密过滤）。上限 32 MB，超出按行截断前段；对话投影从这里重建。
//   - <账本目录>/dsh-state.json：恢复要用的东西——runId 与 nativeId、未关闭的提问（完整题面）。
//     和送达账本用同一个落盘函数（saveDurableJSON），不按大小截断。

const (
	dshRecordsMax     = 32 << 20
	dshRecordsKeep    = 24 << 20 // 截断后留下的上限，留出余量免得每写一行都截一次
	dshStateFile      = "dsh-state"
	dshAskKeepAfter   = 24 * time.Hour // 提问关闭后在 dsh-state 里保留多久
	dshRecordFieldMax = 4096           // 记录里一个文本字段的上限（字符数在调用方截，这里按字节兜底）
)

type dshRecorder struct {
	mu           sync.Mutex
	path         string
	size         int64
	max          int64
	keep         int64
	needsNewline bool
}

func newDSHRecorder(dir, sessionID string) *dshRecorder {
	if dir == "" {
		return &dshRecorder{}
	}
	r := &dshRecorder{path: filepath.Join(dir, safeRecordName(sessionID)+".jsonl"), max: dshRecordsMax, keep: dshRecordsKeep}
	if fi, err := os.Stat(r.path); err == nil {
		r.size = fi.Size()
	}
	return r
}

func safeRecordName(sessionID string) string { return deliveryDigest(sessionID)[:32] }

// add 追加一条白名单记录。调用方只传白名单里的字段（见 acp_updates.go），文本字段必须已过秘密过滤。
func (r *dshRecorder) add(at time.Time, kind string, fields map[string]any) {
	if r == nil || r.path == "" {
		return
	}
	rec := map[string]any{"t": at.UnixMilli(), "kind": kind}
	for k, v := range fields {
		rec[k] = v
	}
	line, err := json.Marshal(rec)
	if err != nil {
		return
	}
	line = append(line, '\n')
	// X16 / E7：本机账本是明文落盘，整行再过一遍出口守卫（范围取全部会话）；跨字段拆开的值
	// 也能在同一行里整段遮掉。
	line = secretEgressText(secretguard.AllSessions, line, secretExitDSHRecord)
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.needsNewline {
		line = append([]byte{'\n'}, line...)
	}
	if err := os.MkdirAll(filepath.Dir(r.path), 0700); err != nil {
		return
	}
	_ = os.Chmod(filepath.Dir(r.path), 0700)
	if r.size+int64(len(line)) > r.max {
		r.truncateLocked()
	}
	f, err := os.OpenFile(r.path, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0600)
	if err != nil {
		return
	}
	n, _ := f.Write(line)
	_ = f.Close()
	r.size += int64(n)
	if n == len(line) {
		r.needsNewline = false
	}
}

// truncateLocked 按行丢掉前段，留下不超过 keep 字节的尾部，并在最前面记一行 truncated。
func (r *dshRecorder) truncateLocked() {
	b, err := os.ReadFile(r.path)
	if err != nil {
		return
	}
	if int64(len(b)) > r.keep {
		b = b[int64(len(b))-r.keep:]
		if i := bytes.IndexByte(b, '\n'); i >= 0 {
			b = b[i+1:]
		}
	}
	head, _ := json.Marshal(map[string]any{"t": time.Now().UnixMilli(), "kind": "truncated"})
	out := append(append(head, '\n'), b...)
	tmp := r.path + ".next"
	if os.WriteFile(tmp, out, 0600) == nil && os.Rename(tmp, r.path) == nil {
		r.size = int64(len(out))
	}
}

// historyEvent 只保存重建对话所需的白名单字段。附件只保存已过滤的元数据。
func (r *dshRecorder) historyEvent(at time.Time, ev dshHistoryFact) {
	switch ev.Kind {
	case dshHistoryUser, dshHistoryUserJoin, dshHistoryUserAttachments, dshHistoryText, dshHistoryThought, dshHistoryTool, dshHistoryTurnOpen, dshHistoryTurnClose:
		fields := map[string]any{"version": 1, "seq": ev.Seq, "event": ev.Kind,
			"turnId": ev.TurnID, "text": ev.Text, "endReason": ev.EndReason, "at": ev.At,
			"projectionId": ev.ProjectionID, "source": ev.Source, "deliveryId": ev.DeliveryID,
			"sender": ev.Sender, "turnState": ev.TurnState, "tool": ev.Tool}
		if ev.Kind == dshHistoryUserAttachments || ((ev.Kind == dshHistoryUser || ev.Kind == dshHistoryUserJoin) && len(ev.Attachments) != 0) {
			fields["attachments"] = ev.Attachments
		}
		r.add(at, "history", fields)
	}
}

// replayHistory reconstructs completed and interrupted projection history.
// A damaged row discards the current turn; later complete turns remain readable.
// 老版正文记录缺用户和边界，不能伪装成可恢复的完整历史。
func (r *dshRecorder) replayHistory() (events, projection []dshHistoryFact, maxSeq int64, incomplete bool) {
	if r == nil || r.path == "" {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	f, err := os.Open(r.path)
	if errors.Is(err, os.ErrNotExist) {
		return
	}
	if err != nil {
		return nil, nil, 0, true
	}
	defer func() { _ = f.Close() }()
	reader := bufio.NewReader(io.LimitReader(f, dshRecordsMax+1))
	var pending []dshHistoryFact
	keepPartial := func() {
		if len(pending) >= 2 && pending[1].Kind == dshHistoryTurnOpen {
			projection = append(projection, pending...)
			last := pending[len(pending)-1]
			projection = append(projection, dshHistoryFact{Kind: dshHistoryTurnClose, TurnID: last.TurnID, At: last.At, TurnState: wire.ConvTurnEnded})
		}
	}
	var read int
	for {
		line, readErr := reader.ReadBytes('\n')
		read += len(line)
		if len(line) == 0 && readErr == io.EOF {
			break
		}
		if read > dshRecordsMax {
			incomplete = true
			break
		}
		if readErr != nil {
			incomplete = true
			r.needsNewline = len(line) > 0 && line[len(line)-1] != '\n'
			break
		}
		var row struct {
			Kind         string                `json:"kind"`
			Version      int                   `json:"version"`
			Seq          int64                 `json:"seq"`
			Event        string                `json:"event"`
			TurnID       string                `json:"turnId"`
			Text         string                `json:"text"`
			EndReason    string                `json:"endReason"`
			At           int64                 `json:"at"`
			ProjectionID string                `json:"projectionId"`
			Source       string                `json:"source"`
			DeliveryID   string                `json:"deliveryId"`
			Sender       *wire.ConvSender      `json:"sender"`
			Attachments  []wire.ConvAttachment `json:"attachments"`
			TurnState    string                `json:"turnState"`
			Tool         *dshHistoryToolView   `json:"tool"`
		}
		if json.Unmarshal(line, &row) != nil || row.Kind == "" {
			incomplete = true
			pending = nil
			continue
		}
		if row.Kind == "history_cursor" {
			if row.Version != 1 || row.Seq <= maxSeq {
				incomplete = true
				pending = nil
			} else {
				maxSeq = row.Seq
			}
			continue
		}
		if row.Kind != "history" {
			if row.Kind == "truncated" || row.Kind == "text" {
				incomplete = true
			}
			continue
		}
		if row.Version != 1 || row.Seq <= maxSeq || row.TurnID == "" {
			incomplete = true
			pending = nil
			continue
		}
		maxSeq = row.Seq
		ev := dshHistoryFact{Seq: row.Seq, Kind: row.Event, TurnID: row.TurnID, Text: row.Text, EndReason: row.EndReason, At: row.At, ProjectionID: row.ProjectionID, Source: row.Source, DeliveryID: row.DeliveryID, Sender: row.Sender, Attachments: row.Attachments, TurnState: row.TurnState, Tool: row.Tool}
		valid := true
		switch ev.Kind {
		case dshHistoryUser:
			if len(pending) > 0 {
				incomplete = true
				keepPartial()
			}
			pending = []dshHistoryFact{ev}
		case dshHistoryTurnOpen:
			valid = len(pending) == 1 && pending[0].TurnID == ev.TurnID
			if valid {
				pending = append(pending, ev)
			}
		case dshHistoryUserJoin, dshHistoryUserAttachments, dshHistoryText, dshHistoryThought, dshHistoryTool, dshHistoryTurnClose:
			valid = len(pending) >= 2 && pending[1].Kind == dshHistoryTurnOpen && pending[0].TurnID == ev.TurnID
			if valid {
				pending = append(pending, ev)
				if ev.Kind == dshHistoryTurnClose {
					events = append(events, pending...)
					projection = append(projection, pending...)
					pending = nil
				}
			}
		default:
			valid = false
		}
		if !valid {
			incomplete = true
			pending = nil
		}
	}
	if len(pending) > 0 {
		incomplete = true
		keepPartial()
	}
	return
}

// recordHistoryLocked records projection facts without retaining a second view or subscribers.
func (s *acpSession) recordHistoryLocked(ev dshHistoryFact) {
	s.seq++
	ev.Seq = s.seq
	if ev.At == 0 {
		ev.At = s.clock.Now().UnixMilli()
	}
	s.rec.historyEvent(s.clock.Now(), ev)
}

// restoreHistoryLocked runs before FIFO/asks and before the new peer starts.
func (s *acpSession) restoreHistoryLocked() {
	_, projection, seq, incomplete := s.rec.replayHistory()
	s.restoreProjectionHistory(projection)
	if incomplete {
		s.convStream.markIncomplete(s.rec.path, "head_skipped")
	}
	s.seq = seq
}

// History is replayed muted so old turns are not reported as new activity.
func (s *acpSession) restoreProjectionHistory(events []dshHistoryFact) {
	s.proj.Muted(true)
	s.proj.Replaying(true)
	s.proj.HoldCommitted(true)
	defer s.proj.Muted(false)
	defer s.proj.Replaying(false)
	defer s.proj.HoldCommitted(false)
	var user dshHistoryFact
	var userID string
	users := make(map[string]dshHistoryFact)
	var textID, text, thoughtID, thought string
	var texts, thoughts int
	var textAt int64
	textHanded := true
	// The live session hands the text to the projection at its flush points, recorded as
	// empty text facts; the replay does the same so a version matches the one committed.
	handText := func(at int64) {
		if textID != "" && !textHanded {
			s.proj.DSHText(textID, text, at)
			textHanded = true
		}
	}
	for _, ev := range events {
		ev.Text = secretText(s.id, ev.Text)
		ev.Attachments = slices.Clone(ev.Attachments)
		for i := range ev.Attachments {
			a := &ev.Attachments[i]
			a.Name, a.Path = secretText(s.id, a.Name), secretText(s.id, a.Path)
		}
		switch ev.Kind {
		case dshHistoryUser:
			user = ev
		case dshHistoryTurnOpen:
			handText(textAt)
			textID, text, thoughtID, thought = "", "", "", ""
			texts, thoughts = 0, 0
			s.proj.DSHTurnOpen(ev.TurnID, ev.At)
			clear(users)
			userID = user.ProjectionID
			if userID == "" {
				userID = fmt.Sprintf("history-user:%d", user.Seq)
			}
			users[userID] = user
			s.proj.DSHUser(userID, user.Text, user.At, user.DeliveryID, user.Source, user.Sender, user.Attachments)
		case dshHistoryUserJoin:
			handText(textAt) // keeps the text ahead of the joined message
			users[ev.ProjectionID] = ev
			s.proj.DSHUser(ev.ProjectionID, ev.Text, ev.At, ev.DeliveryID, ev.Source, ev.Sender, ev.Attachments)
		case dshHistoryUserAttachments:
			id := ev.ProjectionID
			if id == "" {
				id = userID
			}
			if message, ok := users[id]; ok {
				message.Attachments = ev.Attachments
				users[id] = message
				s.proj.DSHUser(id, message.Text, message.At, message.DeliveryID, message.Source, message.Sender, message.Attachments)
			}
		case dshHistoryText:
			thoughtID, thought = "", ""
			if ev.Text == "" {
				handText(ev.At)
				continue
			}
			if textID == "" {
				texts++
				textID = fmt.Sprintf("text:%s:%d", ev.TurnID, texts)
			}
			text += ev.Text
			textAt, textHanded = ev.At, false
		case dshHistoryThought:
			handText(textAt)
			textID, text = "", ""
			if ev.Text == "" {
				continue
			}
			if thoughtID == "" {
				thoughts++
				thoughtID = fmt.Sprintf("thought:%s:%d", ev.TurnID, thoughts)
			}
			thought += ev.Text
			s.proj.DSHThought(thoughtID, thought, ev.At)
		case dshHistoryTool:
			handText(textAt)
			textID, text, thoughtID, thought = "", "", "", ""
			if ev.Tool == nil || ev.Tool.ID == "" {
				continue
			}
			state := wire.ConvActionRunning
			switch ev.Tool.Status {
			case "completed":
				state = wire.ConvActionDone
			case "failed":
				state = wire.ConvActionFailed
			}
			title := secretText(s.id, ev.Tool.Title)
			actionID := "tool:" + ev.TurnID + ":" + ev.Tool.ID
			s.proj.DSHAction(actionID, title, convActionKind(ev.Tool.Kind), title, state, secretText(s.id, ev.Tool.Path), ev.At)
			if ev.Tool.Preview != "" || len(ev.Tool.Changes) > 0 {
				tool := *ev.Tool
				tool.Preview = secretText(s.id, tool.Preview)
				tool.Changes, tool.Patches = slices.Clone(tool.Changes), slices.Clone(tool.Patches)
				for i := range tool.Changes {
					tool.Changes[i].Path = secretText(s.id, tool.Changes[i].Path)
					if i < len(tool.Patches) && tool.Changes[i].Diffable {
						tool.Patches[i] = secretText(s.id, tool.Patches[i])
						s.patchBytes += int64(len(tool.Patches[i]))
					}
				}
				s.proj.DSHActionOutcome(actionID, tool.result(), tool.Changes, tool.Patches)
			}
		case dshHistoryTurnClose:
			handText(textAt)
			state := ev.TurnState
			if state == "" {
				state = wire.ConvTurnDone
			}
			s.proj.DSHTurnClose(ev.TurnID, state, ev.EndReason, ev.At)
		}
	}
	handText(textAt)
}

// dshAskRecord 是一个未关闭的提问（非阻塞 ask_user）的完整题面。重启后卡要原样回来，所以存全文，不存摘要。
type dshAskRecord struct {
	WaitID     string            `json:"waitId"`
	ToolCallID string            `json:"toolCallId,omitempty"`
	Title      string            `json:"title"`
	Options    []dshAskOption    `json:"options"`
	Multi      bool              `json:"multi,omitempty"`
	OpenedAt   time.Time         `json:"openedAt"`
	ClosedAt   time.Time         `json:"closedAt,omitzero"`
	Answer     []string          `json:"answer,omitempty"`
	Extra      map[string]string `json:"extra,omitempty"`
}

type dshAskOption struct {
	ID    string `json:"id"`
	Label string `json:"label"`
}

// Only relay-authored, non-secret identity fields survive a worker resume.
// Never persist the process environment or MCP server arguments.
type dshIdentity struct {
	Purpose        string              `json:"purpose,omitempty"`
	ProjectID      string              `json:"projectId,omitempty"`
	WorkOrderID    string              `json:"workOrderId,omitempty"`
	Role           wire.ActionRole     `json:"role,omitempty"`
	Attempt        uint32              `json:"attempt,omitempty"`
	PermissionMode wire.PermissionMode `json:"permissionMode,omitempty"`
}

type dshStateDoc struct {
	SessionID      string      `json:"sessionId,omitempty"`
	ClosedAt       time.Time   `json:"closedAt,omitzero"`
	CloseCode      string      `json:"closeCode,omitempty"`
	Identity       dshIdentity `json:"identity,omitempty"`
	RunID          string      `json:"runId"`
	NativeID       string      `json:"nativeId,omitempty"`
	ResumeMethod   string      `json:"resumeMethod,omitempty"`
	NativeIDs      []string    `json:"nativeIds,omitempty"`
	Model          string      `json:"model,omitempty"`
	SelectedModel  string      `json:"selectedModel,omitempty"`
	SelectedEffort string      `json:"selectedEffort,omitempty"`
	// Agent / Workspace 是 relay 发 SessionResume 时续接要用的：工作区与智能体名只在本机账本目录里留一份。
	Agent          string         `json:"agent,omitempty"`
	Workspace      string         `json:"workspace,omitempty"`
	Asks           []dshAskRecord `json:"asks,omitempty"`
	IgnoredUpdates map[string]int `json:"ignoredUpdates,omitempty"`
	// InitialPromptClass：首条开场的类别。开场还没送到就重启时，接回后靠它认出这一条。
	InitialPromptClass string `json:"initialPromptClass,omitempty"`
}

// errDSHStateCorrupt：dsh-state 存在但读不出来。续接据此显式失败并说明原因，而不是装作没有记录。
var errDSHStateCorrupt = errors.New("dsh_state_corrupt")

func loadDSHState(dir string) (dshStateDoc, error) {
	var doc dshStateDoc
	if dir == "" {
		return doc, nil // 没有落盘目录就没有记录；不是损坏
	}
	b, err := os.ReadFile(filepath.Join(dir, dshStateFile+".json"))
	if errors.Is(err, os.ErrNotExist) {
		return doc, nil
	}
	if err != nil {
		return doc, err
	}
	if len(b) > 40<<20 {
		return doc, errors.New("state_invalid")
	}
	if err := json.Unmarshal(b, &doc); err != nil {
		return dshStateDoc{}, err
	}
	return doc, nil
}

func (st dshStateDoc) vendorOrLegacy() string {
	vendor := wire.VendorOf(st.Agent)
	if vendor == "" {
		vendor = "deepseek-harness"
	}
	return vendor
}
