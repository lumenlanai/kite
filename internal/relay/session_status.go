package relay

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// session_status.go —— 派发事件协议 v1：派出的会话经 report_status 向派发者自述状态。
// 云鸢能判定的（菜单 / 审批 / 后台仍在跑）自己判；判定不了的（阶段交付、需要批准什么、失败）由会话声明。
// 声明是会话自述，不是用户授权。

// sessionStatus 是会话最近一次自述（会话视图 lastStatus）。
type sessionStatus struct {
	State   string    `json:"state"`
	Summary string    `json:"summary"`
	At      time.Time `json:"at"`
}

type declaredStatuses struct {
	mu sync.Mutex
	// pending：本轮里声明过的非进展状态，等这一轮结束时把 session.idle 降为例行（声明已按它的层级送达）。
	pending map[string]string
	latest  map[string]sessionStatus
	// inputAt / lastGen（牵线 H-3）：成员最后一次收到用户输入 / 新一轮开始的时间，以及那一轮的 generation。
	// 新输入作废之前的自述；行动内授权收起成员要求报告晚于最后一次输入、且那一轮已经结束（是否结束看已落库的历史，
	// 不靠这里的内存，见 App.turnInFlight）。两张表和 latest 一样有上限、会话移除时清掉。
	inputAt map[string]time.Time
	lastGen map[string]string
}

// declaredStatusCap 是 latest / inputAt / lastGen 各自的条数上限。
const declaredStatusCap = 20000

// noteInput：这个会话收到了新输入、新一轮开始（prepareTurnStarted）。之前自述的 done / delivered / failed 作废。
func (d *declaredStatuses) noteInput(sessionID, generation string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.inputAt == nil {
		d.inputAt, d.lastGen = map[string]time.Time{}, map[string]string{}
	}
	if _, known := d.inputAt[sessionID]; !known && len(d.inputAt) >= declaredStatusCap {
		for k := range d.inputAt {
			delete(d.inputAt, k)
			delete(d.lastGen, k)
			break
		}
	}
	d.inputAt[sessionID] = time.Now().UTC()
	d.lastGen[sessionID] = generation
	delete(d.latest, sessionID)
	delete(d.pending, sessionID)
}

// forget：会话被移除，清掉它的自述与输入记录。
func (d *declaredStatuses) forget(sessionID string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	delete(d.latest, sessionID)
	delete(d.pending, sessionID)
	delete(d.inputAt, sessionID)
	delete(d.lastGen, sessionID)
}

// reportIsCurrent：这条自述晚于最后一次输入。
func (d *declaredStatuses) reportIsCurrent(sessionID string, reportedAt time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	return reportedAt.After(d.inputAt[sessionID])
}

// lastGeneration：最近一次输入开的那一轮（relay 重启后为空）。
func (d *declaredStatuses) lastGeneration(sessionID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.lastGen[sessionID]
}

// turnInFlight：此会话此刻有没有一轮没结束。以已落库的历史为准——最近一次 turn.started 还没有对应的 turn.done
// （HasUnconsumedTurnGeneration），relay 重启后仍正确；查不到 / 查不全时按「在跑」处理（偏保守）。
func (a *App) turnInFlight(sessionID string) bool {
	generation := a.declared.lastGeneration(sessionID)
	if generation == "" {
		var complete bool
		generation, complete = a.sessions.LatestTurnGeneration(sessionID)
		if generation == "" {
			return !complete
		}
	}
	return a.sessions.HasUnconsumedTurnGeneration(sessionID, generation)
}

// summaryOf is what the session last said about itself, kept in memory only.
func (d *declaredStatuses) summaryOf(sessionID string) string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.latest[sessionID].Summary
}

func (d *declaredStatuses) note(sessionID, state, cursorRef, summary string) {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.pending == nil {
		d.pending, d.latest = map[string]string{}, map[string]sessionStatus{}
	}
	if state != sessiontools.StatusProgress {
		d.pending[sessionID] = cursorRef
	}
	d.latest[sessionID] = sessionStatus{State: state, Summary: summary, At: time.Now().UTC()}
	if len(d.latest) > 20000 {
		for k := range d.latest {
			delete(d.latest, k)
			break
		}
	}
}

// A successful in-turn submission already tells the host why the member stopped.
func (d *declaredStatuses) coverWithSubmission(sessionID, generation, ref string) {
	if generation == "" {
		return
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.lastGen[sessionID] != generation {
		return
	}
	if d.pending == nil {
		d.pending, d.latest = map[string]string{}, map[string]sessionStatus{}
	}
	d.pending[sessionID] = ref
}

func (a *App) takeDeclaredStatus(sessionID string) (string, bool) {
	d := a.declared
	d.mu.Lock()
	defer d.mu.Unlock()
	ref, ok := d.pending[sessionID]
	if ok {
		delete(d.pending, sessionID)
	}
	return ref, ok
}

func (a *App) lastStatusOf(sessionID string) *sessionStatus {
	d := a.declared
	d.mu.Lock()
	defer d.mu.Unlock()
	st, ok := d.latest[sessionID]
	if !ok {
		return nil
	}
	return &st
}

// eventDetail 解出事件的结构化字段（坏数据当空）。
func eventDetail(ev AgentEvent) map[string]any {
	var d map[string]any
	if len(ev.Payload) > 0 {
		_ = json.Unmarshal(ev.Payload, &d)
	}
	return d
}

type statusRef struct {
	Type  string `json:"type"`
	Value string `json:"value"`
}

var statusRefTypes = map[string]bool{"file": true, "decision": true, "url": true, "commit": true, "pr": true, "session": true}

// agentReportStatus 是 report_status：只开给有人在看的交互会话里的智能体（声明的是它自己）。
func (a *App) agentReportStatus(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct {
		State   string      `json:"state"`
		Summary string      `json:"summary"`
		Refs    []statusRef `json:"refs"`
		Need    *struct {
			Kind     string `json:"kind"`
			Question string `json:"question"`
		} `json:"need"`
	}
	if jsonx.DecodeStrict(raw, &p) != nil || len(p.Refs) > 10 {
		return nil, errors.New("invalid_arguments")
	}
	valid := false
	for _, s := range sessiontools.StatusStates {
		valid = valid || s == p.State
	}
	summary := textx.SanitizeForNotify(p.Summary, 200)
	if !valid || summary == "" {
		return nil, errors.New("invalid_arguments")
	}
	caller := callerSessionOf(c)
	if caller == "" {
		return nil, errors.New("session_required")
	}
	sess, ok := a.sessions.Get(caller)
	if !ok || !a.sessionAccessibleTo(c.Owner, caller) {
		return nil, errors.New("not_found")
	}
	detail := map[string]any{"state": p.State, "summary": summary}
	refs := []map[string]any{}
	for _, r := range p.Refs {
		if !statusRefTypes[r.Type] || strings.TrimSpace(r.Value) == "" || len(r.Value) > 500 || strings.ContainsAny(r.Value, "\x00\x1b\r\n") {
			return nil, errors.New("invalid_arguments")
		}
		refs = append(refs, map[string]any{"type": r.Type, "value": r.Value})
	}
	if len(refs) > 0 {
		detail["refs"] = refs
	}
	if sess.Phase == wire.PhaseTurnRunning && sess.PhaseGeneration != "" {
		detail["generation"] = sess.PhaseGeneration // relay 重启后凭它认出「提问那一轮自己的收尾」
	}
	if p.Need != nil {
		if p.State != sessiontools.StatusNeedsInput && p.State != sessiontools.StatusNeedsApproval {
			return nil, errors.New("invalid_arguments")
		}
		switch p.Need.Kind {
		case "input", "approval", "choice":
		default:
			return nil, errors.New("invalid_arguments")
		}
		detail["need"] = map[string]any{"kind": p.Need.Kind, "question": textx.SanitizeForNotify(p.Need.Question, 300)}
	}
	warnings, err := a.recordReportedLaneFacts(ctx, c.Owner, sess, p.State, p.Refs)
	if err != nil {
		return nil, err
	}
	if len(warnings) > 0 {
		detail["warnings"] = warnings
	}
	class, severity := sessiontools.StatusClass(p.State)
	// 同一会话一分钟内重复同一条声明只记一次（调用方超时重试不会叫醒派发者两次）。
	sum := sha256.Sum256([]byte(p.State + "\x00" + summary))
	dedupe := "status:" + caller + ":" + hex.EncodeToString(sum[:8]) + ":" + strconv.FormatInt(time.Now().Unix()/60, 10)
	if err := a.storeLoopEvent(c.Owner, sessiontools.EventSessionStatus, &sess, "", "", detail, dedupe); err != nil {
		return nil, errors.New("request_unavailable")
	}
	a.declared.note(caller, p.State, dedupe, summary)
	a.broadcastFleet()
	result := map[string]any{"sessionId": caller, "state": p.State, "class": class, "severity": severity,
		"delivery": func() string {
			if a.memberRecipient(nil, sess) == "" {
				return "recorded"
			}
			if class == sessiontools.ClassRoutine {
				return "recorded"
			}
			return "dispatcher"
		}()}
	if len(warnings) > 0 {
		result["warnings"] = warnings
	}
	return result, nil
}
