package relay

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// deliverSubmission consumes a persisted direct-delivery intent. There is
// no public bypass flag on a page or review request. Both downstream stores merge
// on stable identities, making retries safe after a response or final CAS is lost.
func (a *App) deliverSubmission(ctx context.Context, t AgentTask, receipt ActionWorkRecord) (ActionWorkRecord, error) {
	row, err := a.actionWorkRecord(ctx, t, "submission", receipt.ID)
	if err != nil {
		return row, err
	}
	var sub actionSubmission
	if err = json.Unmarshal(row.Data, &sub); err != nil {
		return row, err
	}
	if sub.State == "shown_to_user" || !sub.Forward || sub.State == "host_returned" || sub.State == "host_passed" {
		return row, nil
	}
	if sub.ReviewMode != "direct" || sub.State != "submitted" {
		return row, errors.New("submission_state_invalid")
	}
	if sub.Kind == "debug_page" {
		p := sub.Payload
		payload := debugAskPayload{MachineID: sub.MachineID, MachineLabel: a.machineLabelFor(sub.MachineID), Agent: "", Port: p.Port, Path: p.Path, Title: p.Title, Note: p.Note, ReviewFocus: p.ReviewFocus, SessionID: sub.SourceSession, ReqID: row.ID}
		if sub.Carrier != nil {
			payload.Agent = sub.Carrier.Agent
		}
		// Host-only preview is not a public tunnel. The user receives the ordinary
		// view card and still chooses whether to open the port.
		res := a.createViewFromAsk(ctx, t.Owner, sub.MachineID, payload.Agent, payload, row.ID, ViewParticipant{SessionID: sub.SourceSession}, func(_ string, code string) wire.DebugTunnelRequestResult {
			return wire.DebugTunnelRequestResult{Outcome: wire.DebugAskOutcomeRejected, Code: code}
		})
		if res.Outcome == wire.DebugAskOutcomeRejected {
			return row, errors.New(res.Code)
		}
		sub.DecisionID = res.DecisionID
	} else {
		sub.DecisionID, err = a.deliverSubmissionDecision(ctx, t, row.ID, sub)
		if err != nil {
			return row, err
		}
	}
	sub.State = "shown_to_user" // queued for the user; not a claim that it was read
	row.Data, err = json.Marshal(sub)
	if err != nil {
		return row, err
	}
	relay := dossierActor{Kind: dossierActorRelay}
	return a.dossier.WriteActionRecord(ctx, ActionRecordWrite{Record: row, ExpectedVersion: row.Version, Idem: actionRecordKey(relay, "submission_delivery", row.ID, row.ID), Guard: TaskGuard{Writable: true}, Now: time.Now()})
}

func (a *App) deliverSubmissionDecision(ctx context.Context, t AgentTask, id string, sub actionSubmission) (string, error) {
	question := sub.Payload.Question
	if question == "" {
		question = fmt.Sprintf("请评审会话「%s」成员 %s 的交付。", t.Codename, sub.LaneKey)
	}
	title := strings.TrimSpace(sub.Payload.Title)
	if title != "" {
		question += "\n" + title
	}
	parts := []string{}
	for _, text := range []string{title, sub.Payload.Note, sub.Payload.Context} {
		if strings.TrimSpace(text) != "" {
			parts = append(parts, text)
		}
	}
	contextText := strings.Join(parts, "\n\n")
	for _, ref := range sub.Payload.Artifacts {
		contextText += "\n" + ref.Kind + "：" + ref.Ref
	}
	sid := sub.HostSession
	if sub.ReviewMode == "direct" {
		sid = sub.SourceSession
	}
	d := AgentDecision{ID: "dc_" + digest.JSON([]string{t.ID, id})[:24], Owner: t.Owner, TaskID: t.ID, SessionID: sid, MachineID: sub.MachineID, Question: question, Context: contextText, Options: sub.Payload.Options.Strings(), Persistent: true, CreatedAt: time.Now()}
	d, created, err := a.decisions.CreateDecision(ctx, d)
	if err != nil {
		return "", err
	}
	if created {
		a.broadcastDecision(t.Owner, d)
		a.emitDecisionEvent(t.Owner, d, sessiontools.EventDecisionRequested)
		target := Session{ID: sid, MachineID: sub.MachineID, Title: t.Codename}
		if s, ok := a.sessions.Get(sid); ok {
			target = s
		}
		a.emitAttention(attentionEmission{accountID: t.Owner, session: target, kind: AttentionReview, notifType: "review.request", eventID: d.ID})
	}
	return d.ID, nil
}

func (a *App) memberSubmissionTask(ctx context.Context, owner string, sess Session) (AgentTask, bool, error) {
	if sess.TaskID == "" || sess.TaskRole != taskRoleMember {
		return AgentTask{}, false, nil
	}
	t, err := a.loadCodenameTask(ctx, owner, sess.TaskID)
	if errors.Is(err, errActionNotCodenm) {
		return AgentTask{}, false, nil
	}
	if err != nil {
		return t, true, err
	}
	if t.MainSessionID == sess.ID {
		return t, false, nil
	}
	g, err := governanceOf(t)
	if err != nil {
		return t, true, err
	}
	return t, g.Policy.ReviewMode != "direct", nil
}

func (a *App) routeMemberPage(ctx context.Context, owner string, sess Session, req wire.DebugTunnelRequest) (wire.DebugTunnelRequestResult, bool) {
	t, route, err := a.memberSubmissionTask(ctx, owner, sess)
	if !route {
		return wire.DebugTunnelRequestResult{}, false
	}
	reject := func() (wire.DebugTunnelRequestResult, bool) {
		return wire.DebugTunnelRequestResult{Status: wire.DebugAskRejected, Outcome: wire.DebugAskOutcomeRejected, Code: "submission_unavailable"}, true
	}
	if err != nil {
		return reject()
	}
	key := req.ReqID
	if key == "" {
		key = digest.JSON(req)
	}
	p := submitReviewArgs{dossierTarget: dossierTarget{ActionID: t.ID}, LaneKey: sess.TaskLane, Kind: "debug_page", Payload: submissionPayload{Port: req.Port, Path: req.Path, Title: req.Title, Note: req.Note, ReviewFocus: req.ReviewFocus}, IdempotencyKey: "page_" + digest.JSON([]string{sess.ID, key})}
	raw, err := json.Marshal(p)
	if err != nil {
		return reject()
	}
	out, err := a.submitForReview(ctx, localSessionAgent(owner, sess.ID), raw)
	if err != nil {
		return reject()
	}
	id, _ := out.(map[string]any)["submissionId"].(string)
	return wire.DebugTunnelRequestResult{Status: wire.DebugAskRoutedToHost, Outcome: wire.DebugAskRoutedToHost, SubmissionID: id}, true
}

func (a *App) routeMemberReview(ctx context.Context, owner string, sess Session, req wire.ReviewRequest) (wire.ReviewAnswer, bool, error) {
	t, route, err := a.memberSubmissionTask(ctx, owner, sess)
	if !route || err != nil {
		return wire.ReviewAnswer{}, route, err
	}
	p := submitReviewArgs{dossierTarget: dossierTarget{ActionID: t.ID}, LaneKey: sess.TaskLane, Kind: "report", Payload: submissionPayload{Question: req.Question, Context: req.Context, Options: submissionOptionsFromStrings(req.Options)}, IdempotencyKey: "review_" + digest.JSON([]string{sess.ID, req.ReqID})}
	raw, err := json.Marshal(p)
	if err != nil {
		return wire.ReviewAnswer{}, true, err
	}
	out, err := a.submitForReview(ctx, localSessionAgent(owner, sess.ID), raw)
	if err != nil {
		return wire.ReviewAnswer{}, true, err
	}
	id, _ := out.(map[string]any)["submissionId"].(string)
	return wire.ReviewAnswer{ReqID: req.ReqID, SessionID: sess.ID, Status: wire.ReviewStatusRoutedToHost, SubmissionID: id}, true, nil
}

// This branch runs before any user decision, web stream or lock-screen notice.
func (a *App) routeDaemonMemberReview(machineID string, sess Session, req wire.ReviewRequest) bool {
	if sess.TaskRole != taskRoleMember {
		return false
	}
	if sess.MachineID != machineID {
		return true
	}
	owner := sess.StartedBy
	if owner == "" {
		owner, _, _ = lookupMachineOwner(a.authn, machineID)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	answer, handled, err := a.routeMemberReview(ctx, owner, sess, req)
	if !handled {
		return false
	}
	if err != nil {
		answer = wire.ReviewAnswer{ReqID: req.ReqID, SessionID: sess.ID, Error: "submission_unavailable"}
	}
	a.sendRemoteToOrigin(machineID, wire.TypeReviewResponse, answer)
	return true
}
