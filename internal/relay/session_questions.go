package relay

import (
	"hash/fnv"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

func (a *App) currentSessionQuestions(id string) (wire.TermQuestions, bool) {
	v, ok := a.sessionQuestions.Load(id)
	if !ok {
		return wire.TermQuestions{}, false
	}
	s, found := a.sessions.Get(id)
	if found && s.EndedAt == nil && s.SuspendedAt != nil {
		return wire.TermQuestions{}, false // Hide while disconnected, retain the unanswered batch.
	}
	if !found || !s.Running {
		if found && (reconcileAbsentRecoverable(s, a.sessions.now()) || s.EndedAt == nil && s.Code == "daemon_replaced") {
			return wire.TermQuestions{}, false // Hide while disconnected, retain the unanswered batch.
		}
		a.nativeQuestionWaits.Delete(id)
		a.sessionQuestions.Delete(id)
		return wire.TermQuestions{}, false
	}
	q, _ := v.(wire.TermQuestions)
	return q, q.BatchID != "" && q.Count > 0
}

func (a *App) noteSessionQuestions(ev wire.TermQuestions) error {
	lock := a.questionInputLock(ev.SessionID)
	lock.Lock()
	previous, _ := a.currentSessionQuestions(ev.SessionID)
	if err := a.persistTermQuestions(ev); err != nil {
		lock.Unlock()
		return err
	}
	if previous.Card != nil {
		waitID := previous.Card.WaitID
		if ev.BatchID == "" || (ev.Card != nil && ev.Card.WaitID != waitID) {
			a.releaseQuestionAnswerClaim(ev.SessionID, waitID, "")
		} else if ev.Card != nil && ev.Card.Queued && previous.Card.Phase == wire.ConvPhaseDriving && ev.Card.Phase == "" {
			key := questionAnswerClaimKey(ev.SessionID, waitID)
			if value, ok := a.convAnswerWaits.Load(key); ok {
				if claim, ok := value.(*questionAnswerClaim); ok && ev.Count < claim.count {
					a.convAnswerWaits.CompareAndDelete(key, claim)
				}
			}
		}
	}
	if ev.BatchID == "" {
		a.sessionQuestions.Delete(ev.SessionID)
		a.nativeQuestionWaits.Delete(ev.SessionID)
	} else {
		a.sessionQuestions.Store(ev.SessionID, ev)
	}
	lock.Unlock()
	a.refreshPhaseWaiting(ev.SessionID)
	s, ok := a.sessions.Get(ev.SessionID)
	if !ok || !s.Running {
		return nil
	}
	owner := a.loopOwnerOf(s)
	if owner == "" {
		return nil
	}
	if ev.BatchID == "" {
		a.nativeQuestionWaits.Delete(ev.SessionID)
		if previous.BatchID != "" {
			a.emitLoopEvent(owner, sessiontools.EventSessionResumed, &s, "", "", map[string]any{"reason": "question_answered_or_dismissed", "source": "screen"}, "question-clear:"+s.ID+":"+previous.BatchID)

			if t, ok := a.codenameTaskOfSession(s); ok && t.MainSessionID == s.ID {
				go a.redeliverAfterMainQuestionEnded(t) // 主对话回到可收消息：补送因它停在提问上而没送出的答复
			}
		}
		return nil
	}
	growing := previous.BatchID == ev.BatchID && ev.Count > previous.Count
	if previous.BatchID == ev.BatchID && !growing {
		return nil
	}
	// 记一条按会话限频的日志（批次、题数），方便排查等待状态。
	if ok, skipped := a.questionWaitLog.Allow("question:"+s.ID, time.Now()); ok {
		a.log.Info("会话进入等待作答", zap.String("session", s.ID), zap.String("batch", ev.BatchID), zap.Int("count", ev.Count), zap.Int("suppressed", skipped))
	}
	prompts := make([]string, 0, len(ev.Questions))
	for _, q := range ev.Questions {
		prompts = append(prompts, q.Text)
	}
	dedupe := "question:" + s.ID + ":" + ev.BatchID
	if growing {
		dedupe += ":added:" + uuid.NewString()
	}
	emit := func() {
		a.emitLoopEvent(owner, sessiontools.EventSessionWaiting, &s, "", "", map[string]any{"reason": "question", "kind": "question", "source": "screen", "prompt": textx.SanitizeForNotify(strings.Join(prompts, "\n"), 2000), "count": ev.Count, "questions": ev.Questions, "questionsComplete": ev.Complete, "openKeys": ev.OpenKeys, "batchId": ev.BatchID}, dedupe)
	}
	if ticket, ok := a.nativeQuestionWaits.Load(ev.SessionID); ok && !growing {
		ticket.(*sync.Once).Do(emit)
	} else {
		emit()
	}
	return nil
}

// Codex plan mode emits OSC before painting the pane; Claude's AskUserQuestion hook arrives before the structured
// question frame. Prefer the structured fact, but retain the plain notification for panes that never produce one.
func (a *App) deferQuestionWaiting(sess Session, ev wire.SessionBlocked) {
	if _, present := a.currentSessionQuestions(sess.ID); present {
		return
	}
	ticket := &sync.Once{}
	a.nativeQuestionWaits.Store(sess.ID, ticket)
	// poll-ok: 主信号是提问卡的结构化帧（到了就取消）；这里只给从不出结构化帧的面板留一次兜底。
	time.AfterFunc(500*time.Millisecond, func() {
		current, present := a.nativeQuestionWaits.Load(sess.ID)
		if !present || current != ticket {
			return
		}
		s, found := a.sessions.Get(sess.ID)
		if !found || !s.Running || !s.Blocked || s.BlockedTool != ev.Tool {
			a.nativeQuestionWaits.CompareAndDelete(sess.ID, ticket)
			return
		}
		ticket.Do(func() { a.noteLoopSessionWaiting(s, loopWaitingReason(ev.Tool), ev) })
	})
}

// Reject oversized machine metadata before retaining it or publishing it into
// the durable dispatcher stream. Field limits match the daemon's clamps.
func validSessionQuestionText(ev wire.TermQuestions) bool {
	total := 0
	add := func(text string, limit int) bool {
		total += len(text)
		return utf8.ValidString(text) && utf8.RuneCountInString(text) <= limit && total <= 32768
	}
	if ev.Count > 0 && ev.Mode != "queued" && ev.Mode != "answer" {
		return false
	}
	for _, q := range ev.Questions {
		if !add(q.Text, 2000) || !add(q.Header, 160) || len(q.Options) > 32 {
			return false
		}
		for _, o := range q.Options {
			if !add(o.Label, 1000) || !add(o.Description, 2000) {
				return false
			}
		}
	}
	return !ev.Complete || len(ev.Questions) == ev.Count
}

// Bounded stripes serialize validation + first enqueue with screen updates.
func (a *App) questionInputLock(id string) *sync.Mutex {
	h := fnv.New32a()
	_, _ = h.Write([]byte(id))
	return &a.questionInputLocks[h.Sum32()%uint32(len(a.questionInputLocks))]
}
