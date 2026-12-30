package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"

	"github.com/lumenlanai/kite/ext"
)

func (a *App) DisconnectOwnerStreams(owner string) {
	for _, terminal := range a.hostedSessions(owner, "") {
		terminal.closeWith("access_revoked")
	}
	a.hub.mu.RLock()
	var webs []*wsConn
	for c := range a.hub.webs {
		if c.actor == owner {
			webs = append(webs, c)
		}
	}
	a.hub.mu.RUnlock()
	for _, c := range webs {
		c.close()
	}
	a.notificationStreams.closeOwner(owner)
}

func (a *App) DisconnectMachineStreams(id string) {
	a.hub.CloseDaemon(id)
	if a.tunnelStreams != nil {
		a.tunnelStreams.CloseMachine(id)
	}
}

// Account deletion removes the finalization outbox too. Transfer its frozen
// shell audit first, using the existing durable dedupe path and retention policy.
func (a *App) preserveAccountShellAudits(ctx context.Context, db *sql.DB, sessionIDs []string) error {
	for _, sid := range sessionIDs {
		rows, err := db.QueryContext(ctx, `SELECT finalization_key,machine_id,shell_audit FROM terminal_session_finalization WHERE session_id=? AND shell_audit IS NOT NULL`, sid)
		if err != nil {
			return err
		}
		var intents []ext.ShellCloseAuditIntent
		for rows.Next() {
			intent := ext.ShellCloseAuditIntent{SessionID: sid}
			var raw []byte
			if err = rows.Scan(&intent.Key, &intent.MachineID, &raw); err == nil {
				err = json.Unmarshal(raw, &intent.Audit)
			}
			if err != nil {
				return errors.Join(err, rows.Close())
			}
			intents = append(intents, intent)
		}
		if err = errors.Join(rows.Err(), rows.Close()); err != nil {
			return err
		}
		for _, intent := range intents {
			if err = a.Runtime().EnsureShellCloseAudit(intent); err != nil {
				return err
			}
		}
	}
	return nil
}

// Revocation has completed before this sweep. Drain every frozen restart audit
// intent before deleting either actor-owned or machine-owned business rows.
// Keep the existing checked writer and dedupe target; no writer runs in a SQL TX.
func (a *App) PreserveAccountRestartAudits(ctx context.Context, db *sql.DB, owner string, machines []string) error {
	clauses := []string{"actor=?"}
	args := []any{owner}
	for _, machine := range machines {
		clauses = append(clauses, "machine_id=?")
		args = append(args, machine)
	}
	rows, err := db.QueryContext(ctx, "SELECT "+ext.RestartReceiptColumns+" FROM restart_receipts WHERE audit_pending=1 AND ("+strings.Join(clauses, " OR ")+")", args...)
	if err != nil {
		return err
	}
	var intents []ext.RestartReceipt
	for rows.Next() {
		row, scanErr := scanRestartReceipt(rows)
		if scanErr != nil {
			return errors.Join(scanErr, rows.Close())
		}
		intents = append(intents, ext.RestartReceipt(row))
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		return err
	}
	for _, row := range intents {
		if err = a.Machines().EnsureRestartReceiptAudit(ctx, &row); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) prepareAccountSessionLocked(ctx context.Context, sid string) error {
	if a.resumeInflight != nil && a.resumeInflight.active(sid) {
		return errors.New("account session resume in progress")
	}
	sess, ok := a.sessions.Get(sid)
	if !ok {
		return nil
	}
	if sess.EndedAt == nil {
		if _, _, err := a.Sessions().DoneDurable(sid, "account_removed", false); err != nil {
			return err
		}
		sess, _ = a.sessions.Get(sid)
	}
	if sess.EndedAt == nil {
		return errors.New("account session end was not durable")
	}
	code := sess.Code
	if code == "" {
		code = "account_removed"
	}
	// Account deletion never discards failed historical audit/traffic finalization.
	if err := a.Sessions().FinalizeAndConvergeEndedSessionLocked(ctx, sid, code, "", false); err != nil {
		return err
	}
	return a.Agents().NoteTaskSessionRemoved(ext.RemovedTaskSession{
		SessionTitleInput: ext.SessionTitleInput{Title: sess.Title, TitleSource: sess.TitleSource, TaskID: sess.TaskID, TaskLane: sess.TaskLane},
		ID:                sess.ID, TaskRole: sess.TaskRole, MachineID: sess.MachineID, Agent: sess.Agent, Workspace: sess.Workspace,
		Goal: sess.Goal, Code: sess.Code, StartedAt: sess.StartedAt, EndedAt: sess.EndedAt, LastNotice: sess.LastNotice,
	})
}

func (a *App) DeleteOwnerRuntime(ctx context.Context, actor string) error {
	if err := a.purgeOwnerSSH(ctx, actor); err != nil {
		return fmt.Errorf("delete account SSH credentials before purge: %w", err)
	}
	if err := a.flowStore().purgeOwner(ctx, actor); err != nil {
		return fmt.Errorf("delete account flows before purge: %w", err)
	}
	if a.mcp != nil && a.mcp.store.db != nil {
		if err := a.mcp.store.purgeOwner(ctx, actor); err != nil {
			return err
		}
		a.mcp.upstream.dropMemberSessions(actor)
	}
	if a.notifyChannels != nil {
		a.notifyChannels.ForgetOwner(actor)
	}
	if a.notifySubs != nil {
		if _, mysqlBacked := a.notifySubs.(*mysqlNotifySubscriptionStore); !mysqlBacked {
			if err := a.notifySubs.deleteOwner(ctx, actor); err != nil {
				return err
			}
		}
	}
	if repo := a.Agents().AgentSayHi(); repo != nil {
		if err := repo.DeleteAccount(ctx, actor); err != nil {
			return fmt.Errorf("delete account say-hi data before purge: %w", err)
		}
	}
	if a.actionRuntime != nil {
		if err := a.actionRuntime.DeleteAccount(ctx, actor); err != nil {
			return fmt.Errorf("delete account action runtime before purge: %w", err)
		}
	}
	// 通知推送流日志里有通知标题与正文的副本，注销同样要清。
	if log := a.Notify().NotificationLog(); log != nil {
		if err := log.DeleteNotificationStreamAccount(ctx, actor); err != nil {
			return fmt.Errorf("delete account notification stream before purge: %w", err)
		}
	}
	return nil
}

func (a *App) DeleteMemoryMachines(ids []string) (machines, sessions int, err error) {
	for _, id := range ids {
		a.forgetOwnerMachine(id)
		a.hub.CloseDaemon(id)
		for _, s := range a.sessions.ListByMachine(id) {
			deleted, deleteErr := a.Sessions().DeleteDurable(s.ID)
			if deleteErr != nil {
				return machines, sessions, deleteErr
			}
			if deleted {
				a.resumeInflight.clear(s.ID)
				a.Runtime().ForgetSessionTurnGenerations(s.ID)
				sessions++
			}
		}
		machines++
	}
	return
}

func (a *App) DeleteOwnerArchives(ctx context.Context, actor string) (archives int, err error) {
	// The legacy in-memory account-removal path already has platform tombstone
	// authorization. It must not create a decision addressed to the removed account.
	index := a.Blobs().ArchiveRepo()
	objects := a.Blobs().ArchiveStore()
	rows, archiveErr := index.ListByAccount(ctx, actor, 0)
	if archiveErr != nil {
		return archives, archiveErr
	}
	for _, row := range rows {
		keys, err := a.RecordObjectKeys(ctx, row)
		if err != nil {
			return archives, err
		}
		for _, key := range keys {
			if key != "" {
				if archiveErr = objects.Delete(ctx, key); archiveErr != nil {
					return archives, archiveErr
				}
			}
		}
		row.Status = ext.ArchiveStatusDeleted
		if archiveErr = index.Save(ctx, row); archiveErr != nil {
			return archives, archiveErr
		}
		archives++
	}
	if db := a.sqlDB(); db != nil {
		if err := a.deleteOwnerConvStreams(ctx, db, actor); err != nil {
			return archives, err
		}
	}
	return archives, nil
}

func (a *App) DeleteOwnerActions(ctx context.Context, actor string) error {
	requests, err := a.handoffRequests.list(ctx, actor, "")
	if err != nil {
		return fmt.Errorf("list account handoff requests: %w", err)
	}
	for _, request := range requests {
		if err := a.handoffRequests.remove(ctx, request.ID); err != nil {
			return fmt.Errorf("delete account handoff requests: %w", err)
		}
	}
	// 陪同行动（任务、交接说明、对话快照与收尾记录）同样是这个账号的数据。
	// 放在删会话之后：删会话时的留痕钩子会先写快照，这里一并清掉。
	if a.tasks != nil {
		if err := a.tasks.DeleteAccount(ctx, actor); err != nil {
			return fmt.Errorf("delete account companion actions: %w", err)
		}
	}
	if a.dossier != nil {
		if err := a.dossier.DeleteAccount(ctx, actor); err != nil {
			return fmt.Errorf("delete account action dossiers: %w", err)
		}
	}
	// 行动的派发者记录与行动内授权票（牵线 H-3）。
	if err := a.actionGrants.deleteOwner(ctx, actor); err != nil {
		return fmt.Errorf("delete account action grants: %w", err)
	}
	a.uiPrefs.deleteOwner(actor)
	if a.rules != nil {
		a.rules.DeleteOwner(actor)
	}
	return nil
}

func (a *App) DeleteOwnerEventSeals(ctx context.Context, actor string) error {
	// 行动结束后固化下来的成员动态同属这个账号。
	if events := a.Agents().AgentEvents(); events != nil {
		if err := events.DeleteTaskEventSeals(ctx, actor); err != nil {
			return fmt.Errorf("delete account member event seals: %w", err)
		}
	}
	return nil
}

func (a *App) forgetOwnerPurposes(owner string) error {
	pctx, pcancel := a.Machines().PurposeCtx()
	err := a.purposes.repo.ForgetOwner(pctx, owner)
	pcancel()
	a.purposes.invalidate(owner)
	return err
}

func (a *App) deleteSessionAndTraffic(sid string) (bool, error) {
	deleted, deleteErr := a.Sessions().DeleteDurable(sid)
	if deleteErr != nil {
		return false, deleteErr
	}
	if deleted {
		a.resumeInflight.clear(sid)
		a.Runtime().ForgetSessionTurnGenerations(sid)
		a.traffic.Forget(sid)
	}
	return deleted, nil
}

func (a *App) MachineSessionIDs(ids []string) []string {
	var sessionIDs []string
	for _, id := range ids {
		for _, sess := range a.Sessions().ListMachineSessions(id) {
			sessionIDs = append(sessionIDs, sess.ID)
		}
	}
	return sessionIDs
}

func (a *App) PurgeResidentOwner(ctx context.Context, owner string, machines []string) error {
	if err := a.purgeGroupOwner(ctx, owner); err != nil {
		return err
	}
	if a.cache == nil {
		return nil
	}
	return a.cache.PurgeOwner(context.WithValue(ctx, residentPurgeKeyCL{}, residentPurgeTargetsCL{owner: owner, machines: machines}), owner)
}

func (a *App) OwnerSessionIDs(owner string) []string {
	var ids []string
	for _, s := range a.Sessions().ListSessions() {
		if s.StartedBy == owner {
			ids = append(ids, s.ID)
		}
	}
	return ids
}

func (a *App) OwnerArchives(ctx context.Context, owner string) ([]ext.SessionArchive, error) {
	return a.Blobs().ArchiveRepo().ListByAccount(ctx, owner, 0)
}

func (a *App) ArchiveBackend() string { return a.Blobs().ArchiveStore().Backend() }

func (a *App) DeleteArchiveObject(ctx context.Context, key string) error {
	return a.Blobs().ArchiveStore().Delete(ctx, key)
}

func (a *App) RemoveOwnerMachineTokens(id string) (bool, error) {
	return a.Identity().Authn().RemoveMachineTokens(id)
}

func (a *App) forgetOwnerMachine(id string) {
	a.Web().Remove(id)
	a.upgradeScheduler.forget(id)
}

func (a *App) LockRestartResultCtx(ctx context.Context, id string) (func(), error) {
	return a.restartResultLocks.LockCtx(ctx, id)
}

func (a *App) SendAuditAlert(entry ext.AuditEntry, reason string) {
	pickAlerter(a.cfg, a.log).Alert(entry, reason)
}

func (a *App) PrepareDurableOwnerPurge(ctx context.Context, db *sql.DB, machines, sessionIDs []string) error {
	for _, sid := range sessionIDs {
		if err := a.prepareAccountSessionLocked(ctx, sid); err != nil {
			return err
		}
	}
	if err := a.preserveAccountShellAudits(ctx, db, sessionIDs); err != nil {
		return err
	}

	for _, id := range machines {
		if _, err := a.RemoveOwnerMachineTokens(id); err != nil {
			return err
		}
	}
	for _, sid := range sessionIDs {
		if _, err := db.ExecContext(ctx, `DELETE FROM session_tool_commands WHERE JSON_UNQUOTE(JSON_EXTRACT(result,'$.sessionId'))=?`, sid); err != nil {
			return err
		}
	}
	return nil
}

func (a *App) DeleteRevokedOwnerState(owner string, machineIDs, sessionIDs []string) (machines, sessions int, err error) {
	for _, sid := range sessionIDs {
		deleted, deleteErr := a.deleteSessionAndTraffic(sid)
		if deleteErr != nil {
			return machines, sessions, deleteErr
		}
		if deleted {
			sessions++
		}
	}
	for _, id := range machineIDs {
		a.forgetOwnerMachine(id)
		machines++
	}

	return machines, sessions, a.forgetOwnerPurposes(owner)
}

// deleteOwner 注销账号时清掉这个账号的派发者记录与授权票。
func (s *actionGrantStore) deleteOwner(ctx context.Context, owner string) error {
	if s == nil {
		return nil
	}
	return s.deleteApprovalOwnerCA2(ctx, owner, func(ctx context.Context) error {

		if s.db != nil {
			for _, q := range []string{`DELETE FROM agent_task_dispatch_grants WHERE owner=?`, `DELETE FROM agent_task_dispatchers WHERE owner=?`, `DELETE FROM agent_task_concurrency WHERE owner=?`} {
				if _, err := s.db.ExecContext(ctx, q, owner); err != nil {
					return err
				}
			}
			if err := s.purgeApprovalRowsCA2(ctx, owner); err != nil {
				return err
			}
			for _, q := range []string{`DELETE FROM action_member_reservations WHERE owner=?`, `DELETE FROM account_action_defaults WHERE owner=?`} {
				if _, err := s.db.ExecContext(ctx, q, owner); err != nil {
					return err
				}
			}

			return nil
		}
		s.mu.Lock()
		defer s.mu.Unlock()
		for id, g := range s.grants {
			if g.Owner == owner {
				delete(s.grants, id)
				delete(s.limits, id)
			}
		}
		for id, ap := range s.approvals {
			if ap.Owner == owner {
				delete(s.approvals, id)
			}
		}
		delete(s.defaults, owner)
		return nil

	})
}

func (r *actionQuotaReqRouter) forgetOwnerSB(owner string) {
	r.mu.Lock()
	for key := range r.versionsSB {
		if key.owner == owner {
			delete(r.versionsSB, key)
		}
	}
	r.mu.Unlock()
}

func (s *actionGrantStore) deleteApprovalOwnerCA2(ctx context.Context, owner string, fn func(context.Context) error) error {
	if s == nil || s.approvalEntity == nil {
		return fn(ctx)
	}
	ids, _, err := s.approvalOwnerIDs.Get(ctx, owner)
	if err != nil {
		return err
	}
	sort.Strings(ids)
	var write func(context.Context, int) error
	write = func(ctx context.Context, i int) error {
		if i == len(ids) {
			return fn(ctx)
		}
		return s.approvalEntity.Write(ctx, ids[i], func(ctx context.Context) error { return write(ctx, i+1) })
	}
	return s.approvalEntity.Write(ctx, "", func(ctx context.Context) error { return write(ctx, 0) })
}

func (s *actionGrantStore) purgeApprovalRowsCA2(ctx context.Context, owner string) error {
	_, err := s.db.ExecContext(ctx, "DELETE FROM action_approvals WHERE owner=?", owner)
	return err
}

// closeOwner ends only the notification and delegate event streams for this account.
// Streams use either owner or owner\x00app as the group key.
func (h *sseStreamHub) closeOwner(owner string) {
	if h == nil {
		return
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	for group, peers := range h.groups {
		if group != owner && !strings.HasPrefix(group, owner+"\x00") {
			continue
		}
		for sub := range peers {
			if h.removeLocked(sub) {
				close(sub.superseded)
			}
		}
	}
}

// deleteOwner 注销账号时清掉这个账号的偏好。有库时由 accountDeletionTables 统一清，这里只管内存兜底。
func (s *uiPrefsStore) deleteOwner(owner string) {
	if s == nil || s.db != nil {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	delete(s.m, owner)
}

func (a *App) PurgeTrafficMachinesCA2(ids []string) {
	// Finish any detached ownership resolution while tokens still exist. Pending
	// snapshots then carry the real owner and are removed by Registry.PurgeOwner.
	a.Runtime().WithTrafficStageLock(func() {
		keep := map[string]bool{}
		for _, id := range ids {
			keep[id] = true
		}
		a.traffic.mu.Lock()
		defer a.traffic.mu.Unlock()
		for id, row := range a.traffic.bySession {
			if keep[row.machineID] {
				delete(a.traffic.bySession, id)
			}
		}
	})
}

// Account deletion owns the three CA1 cached tables. Keep all three write
// scopes around the original transaction so each alias is dropped after Commit.
func (a *App) WriteAccountAuthorizationCA1(ctx context.Context, owner string, fn func(context.Context) error) error {
	return a.writeAuthorizationCA1(ctx, owner, func(ctx context.Context) error {
		return a.pluginAccountWrite(ctx, owner, fn)
	})
}

// pluginAccountWrite 把 fn 包进插件登记的写作用域：先登记的在外层。
func (a *App) pluginAccountWrite(ctx context.Context, owner string, fn func(context.Context) error) error {
	run := fn
	for i := len(a.pluginHooks.accountWrites) - 1; i >= 0; i-- {
		scope, inner := a.pluginHooks.accountWrites[i], run
		run = func(ctx context.Context) error { return scope(ctx, owner, inner) }
	}
	return run(ctx)
}
