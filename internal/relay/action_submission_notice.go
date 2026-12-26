package relay

import (
	"context"
	"encoding/json"
	"time"

	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/notify"
)

func (a *App) notifyCredentialSubmission(t AgentTask, row ActionWorkRecord, sub actionSubmission) error {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	current, err := a.loadCodenameTask(ctx, t.Owner, t.ID)
	if err != nil {
		return err
	}
	detail := map[string]any{"submissionId": row.ID, "submissionVersion": row.Version, "laneKey": sub.LaneKey, "kind": sub.Kind, "taskId": t.ID, "submittedBy": sub.SubmittedBy, "sourceKind": "credential", "summary": "会话「" + current.Codename + "」的「" + sub.LaneKey + "」交来了成果，等待评审。", "v": sessiontools.EventVersion}
	if host, live := a.sessions.Get(current.MainSessionID); live && a.mainHosted(current) && current.codenameState() != actionStateUnhosted {
		detail["machineId"] = host.MachineID
		detail["sourceEventId"] = "submission:" + t.ID + ":" + row.ID + ":" + host.ID
		class, severity := sessiontools.ClassifyEvent(sessiontools.EventSubmissionRequested, detail)
		detail["class"], detail["severity"] = class, severity
		raw, err := json.Marshal(detail)
		if err != nil {
			return err
		}
		// Credential submissions have no source session. Record the current recipient
		// explicitly; do not invent a member/session as the author.
		event, _, err := a.agentEvents.AppendAgentEvent(ctx, AgentEvent{Owner: t.Owner, Kind: sessiontools.EventSubmissionRequested, SessionID: host.ID, DispatcherSession: host.ID, Payload: raw}, "submission:"+t.ID+":"+row.ID+":"+host.ID)
		if err != nil {
			return err
		}
		a.agentEventWaiters.notify(t.Owner)
		return a.upsertMemberNotice(ctx, memberNoticeRow{Owner: t.Owner, Recipient: host.ID, Member: host.ID, Event: event, Status: "pending"})
	}
	todo := ActionTodo{submissionID: row.ID, Owner: t.Owner, TaskID: t.ID, Who: "host", Kind: todoKindDo, State: "open", Body: "请为会话「" + current.Codename + "」安排评审，查看「" + sub.LaneKey + "」交来的成果。", LaneKey: sub.LaneKey, Refs: []string{"submission:" + row.ID}, CreatedAt: time.Now().UTC(), UpdatedAt: time.Now().UTC()}
	key := &WriteKeyClaim{Key: "submission_todo_" + digest.JSON(row.ID)[:32], Op: "submission_todo", ArgsSHA: digest.JSON([]string{t.ID, row.ID})}
	if _, err = a.dossier.EnsureActionTodo(ctx, todo, key); err != nil {
		return err
	}
	updated, err := a.loadCodenameTask(ctx, t.Owner, t.ID)
	if err != nil {
		return err
	}
	a.cacheTask(updated)
	if a.notifyEnabled() {
		_, _, err = a.notify.Emit(ctx, notify.EmitInput{AccountID: t.Owner, Type: notify.TypeAgentNotice, Category: notify.CategorySession, Title: "会话有新成果", Body: "会话「" + current.Codename + "」有一个成员交来了成果，等待评审。请到会话概览查看。", Payload: jsonx.Must(map[string]string{"actionId": t.ID, "submissionId": row.ID, "noticeKind": "action_submission", "actionCodename": current.Codename}), DedupeKey: "submission_unhosted:" + t.ID + ":" + row.ID})
		if err != nil {
			return err
		}
	}
	a.broadcastFleet()
	return nil
}

func (s *memActionDossierStore) EnsureActionTodo(ctx context.Context, todo ActionTodo, key *WriteKeyClaim) (ActionTodo, error) {
	return s.ensureActionTodoCA2(ctx, todo, key)
}

func (s *mysqlActionDossierStore) EnsureActionTodo(ctx context.Context, todo ActionTodo, key *WriteKeyClaim) (ActionTodo, error) {
	return s.ensureActionTodoWriteCA2(ctx, todo, key)
}

func (s *mysqlActionDossierStore) rawEnsureActionTodoCA2(ctx context.Context, todo ActionTodo, key *WriteKeyClaim) (ActionTodo, error) {
	tx, err := s.lockTaskTx(ctx, todo.Owner, todo.TaskID, TaskGuard{Writable: true})
	if err != nil {
		return todo, err
	}
	defer func() { _ = tx.Rollback() }()
	if raw, found, err := claimKeyTx(ctx, tx, todo.Owner, todo.TaskID, key, todo.UpdatedAt); err != nil {
		return todo, err
	} else if found {
		err = json.Unmarshal(raw, &todo)
		return todo, err
	}
	if err := checkTodoQuotaTx(ctx, tx, todo.Owner, todo.TaskID, 1, todo.submissionID); err != nil {
		return todo, err
	}
	rev, err := advanceDossierCursorTx(ctx, tx, todo.Owner, todo.TaskID, "relay", todo.UpdatedAt)
	if err != nil {
		return todo, err
	}
	todo.Rev = rev
	result, err := tx.ExecContext(ctx, `INSERT INTO agent_task_todos(task_id,owner,body,who,state,lane_key,decision_id,refs_json,created_at,updated_at,kind,links_json,version,done_by,rev,submission_id) VALUES(?,?,?,?,?,?,'',?,?,?,?,NULL,1,'',?,?)`, todo.TaskID, todo.Owner, todo.Body, todo.Who, todo.State, todo.LaneKey, jsonOrNil(todo.Refs), todo.CreatedAt, todo.UpdatedAt, todo.Kind, todo.Rev, todo.submissionID)
	if err != nil {
		return todo, err
	}
	todo.ID, err = result.LastInsertId()
	if err != nil {
		return todo, err
	}
	todo.Version = 1
	if err = rememberKeyTx(ctx, tx, todo.Owner, todo.TaskID, key, todo, todo.UpdatedAt); err != nil {
		return todo, err
	}
	return todo, tx.Commit()
}

// A credential submission is addressed to the action host, rather than a child
// reporting to a dispatcher. Recheck the recipient when draining after handoff.
func (a *App) credentialSubmissionRecipient(row memberNoticeRow) (string, bool) {
	if row.Event.Kind != sessiontools.EventSubmissionRequested {
		return "", false
	}
	var detail struct {
		TaskID     string `json:"taskId"`
		SourceKind string `json:"sourceKind"`
	}
	if json.Unmarshal(row.Event.Payload, &detail) != nil || detail.SourceKind != "credential" {
		return "", false
	}
	t, found := a.taskOf(detail.TaskID)
	if !found || t.Owner != row.Owner || t.EndedAt != nil || t.DeletedAt != nil {
		return "", true
	}
	if _, live := a.mainLive(t); !live {
		return holdRecipient(t.ID), true
	}
	return t.MainSessionID, true
}
