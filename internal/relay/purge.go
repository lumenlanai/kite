package relay

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"go.uber.org/zap"
)

// 剩余信息清除：驱逐机器 / 注销账号后级联清除残留信息——会话（含事件）+ 归档（OSS 三对象 + 索引）。
// token 已由 deleteMachine 的 authn.Remove 吊销 + removed。
//
// 红线：审计流水**不删**（E2 append-only ≥180 天，与 E9「清残留」正交——审计是追责证据、不属「残留信息」）。
// 内存 token 解密缓冲清零（E9）由 verifyEncrypted 的 defer Zero(plain) 负责。

// purgeMachineData 清除一台机器的残留信息，返回删除的会话 / 归档数。审计落 security.purge。
//
// purgeArchives（删机归档=用户自行决定）：
//   - **false（默认）**：只清**活会话**（含事件）+ 吊销 token（调用方已做）+ 断连；**归档一行不动**——
//     历史归档是用户资产，删机默认保留（归档行独立于 registry，前端归档页仍可按 machineID 列出已移除机器归档）。
//   - **true**：为该机归档生成永久删除预览票；字节仍保留，归档本人确认后执行清理。
//
// 审计流水恒不删（append-only ≥180 天，与清残留正交）。注销账号走 purgeAccountData（另论、维持全清）。
// prepareSessionsForPurgeLocked requires the caller to hold the machine lifecycle
// stripe and every current session lifecycle stripe until the subsequent Delete.  This
// prevents a daemon session.started from appearing between finalization preflight and
// irreversible machine/account removal.
func (a *App) prepareSessionsForPurgeLocked(ctx context.Context, machineID, code string) error {
	// Preflight the whole set before mutating any lifecycle. A resume already routed to
	// the daemon can still return a reliable started decision; purging its session or
	// machine underneath that in-flight reservation creates an orphan-start race.
	for _, candidate := range a.sessions.ListByMachine(machineID) {
		if a.resumeInflight != nil && a.resumeInflight.active(candidate.ID) {
			return fmt.Errorf("session %s is currently resuming", candidate.ID)
		}
	}
	for _, candidate := range a.sessions.ListByMachine(machineID) {
		sess := candidate
		// 已经终结的历史会话走 best-effort，不再阻断删机（2026-08-07 事故）。
		//
		// 原先对该机**每一条**会话（含早已 EndedAt 的历史会话）都重跑一遍完整收口，每条约 5~8 次
		// MySQL 往返，还会因事件被保留期裁剪而重新 AppendDurable → 触发 broadcastFleet 全站机群快照
		// 重算。所有删除动作又都排在这个循环之后，于是任一条失败就整体 503、且不保留任何进度，重试
		// 从第一条重来 —— 会话攒得多的老机器与离线机因此**实际删不掉**，用户只看到一句
		// 「请稍后重试」，而重试永远走同一条死路。
		//
		// 数据安全承诺只落在**活会话**上：它的终结证据必须先 durable 落库，失败就得 503 让用户重试
		// （不能让一条还在跑的会话被无声抹掉）。历史会话的收口早已完成或已进 outbox，这里再补一次
		// 只是锦上添花，失败记日志、由 runTerminalFinalizationOutbox 的 reconcile 继续兜底即可。
		//
		// 历史会话的收口补偿同时**不再发通知**（事故的第二半）：「会话已结束」是给用户的
		// 即时消息，本次真正被结束的那几条值得告诉他；而这台机器上几个月前就结束的会话也会在这个
		// 循环里各补一遍收口，每条都带一封站内信 + 一条锁屏推送。老机器攒下几百条会话，移除的瞬间
		// 就是几百条「会话已结束」灌到手机上，说的全是他早就知道的旧事——纯打扰，且量越大越像故障。
		// 收口的另外三件事（流量结账 / shell 审计 / 运营埋点）与打扰无关，照做不误。
		historical := sess.EndedAt != nil
		notice := notifySessionOwner
		if historical {
			notice = silentFinalization
		}
		if !historical {
			transitioned, _, err := a.sessions.DoneDurable(sess.ID, code, false)
			if err != nil {
				return fmt.Errorf("persist session end before purge: %w", err)
			}
			if !transitioned {
				if current, ok := a.sessions.Get(sess.ID); ok {
					sess = current
				}
			} else {
				sess, _ = a.sessions.Get(sess.ID)
			}
		}
		if sess.EndedAt == nil {
			return fmt.Errorf("session %s has no durable end before purge", sess.ID)
		}
		finalCode := sess.Code
		if finalCode == "" {
			finalCode = code
		}
		if err := a.finalizeAndConvergeEndedSessionLocked(ctx, sess.ID, finalCode, "", notice); err != nil {
			if historical {
				a.log.Warn("relay: 历史会话收口失败，不阻断移除（交由终结 outbox 异步收敛）",
					zap.String("machine", machineID), zap.String("session", sess.ID), zap.Error(err))
				continue
			}
			return fmt.Errorf("converge session finalization before purge: %w", err)
		}
	}
	// Preserve every task member before credentials or registry rows are removed.
	for _, sess := range a.sessions.ListByMachine(machineID) {
		if err := a.noteTaskSessionRemoved(sess); err != nil {
			return fmt.Errorf("preserve action member before purge: %w", err)
		}
	}

	return nil
}

func (a *App) purgeMachineDataWithCredentialLocked(ctx context.Context, machineID, actor string, purgeArchives bool,
	credentialMutation func() error,
) (sessions, archives int, groups []machinePurgeGroup, err error) {
	candidates := a.sessions.ListByMachine(machineID)
	archivedIDs, err := a.sessions.repo.ListArchivedSessionIDsByMachine(machineID)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("list archived sessions before purge: %w", err)
	}
	sessionIDs := make([]string, 0, len(candidates)+len(archivedIDs))
	for _, sess := range candidates {
		sessionIDs = append(sessionIDs, sess.ID)
	}
	sessionIDs = append(sessionIDs, archivedIDs...)
	unlockSessions := a.lockSessionLifecycles(sessionIDs)
	defer unlockSessions()
	archivedIDs, err = a.sessions.repo.ListArchivedSessionIDsByMachine(machineID)
	if err != nil {
		return 0, 0, nil, fmt.Errorf("list archived sessions before purge: %w", err)
	}
	// End every lifecycle and durably hand off shell audit/notification/traffic before
	// deleting the session row or its history.  A transient 0044/auth failure must leave
	// the evidence available for a safe retry.
	if err := a.prepareSessionsForPurgeLocked(ctx, machineID, "machine_removed"); err != nil {
		return 0, 0, nil, err
	}
	// 0) 永久移机必须同步撤销该机的 say-hi opt-in。否则稳定指纹会让重新入册
	// 继续使用同 machine_id，隐藏的旧策略会在未经用户再次同意时复活。历史运行账本保留。
	if a.agentSayHi != nil {
		if err := a.agentSayHi.DeleteMachine(ctx, actor, machineID); err != nil {
			return 0, 0, nil, fmt.Errorf("delete machine say-hi policy before purge: %w", err)
		}
	}
	if err := a.removeMachineReadiness(ctx, machineID); err != nil {
		return 0, 0, nil, fmt.Errorf("delete machine readiness before purge: %w", err)
	}
	if credentialMutation != nil {
		if err := credentialMutation(); err != nil {
			return 0, 0, nil, fmt.Errorf("durably remove machine credential before purge: %w", err)
		}
	}
	if purgeArchives {
		if a.sqlDB() != nil || a.storage != nil && a.storage.db != nil {
			archives, groups, err = a.fencePurgeArchives(ctx, machineID, actor)
		} else {
			archives, err = a.purgeArchivesForMachines(ctx, []string{machineID})
		}
		if err != nil {
			return 0, 0, nil, err
		}
	}
	deleteResident := a.sessions.DeleteDurable
	deleteArchived := a.sessions.repo.DeleteSession
	if !purgeArchives {
		deleteResident = a.sessions.DeleteDurableKeepingConversation
		deleteArchived = a.sessions.repo.DeleteSessionKeepingConversation
	}
	// 1) 活会话（含事件）：逐个 Delete（已级联删事件，session.go）。断连后活会话无意义，无条件清。
	for _, s := range a.sessions.ListByMachine(machineID) {
		deleted, deleteErr := deleteResident(s.ID)
		if deleteErr != nil {
			return sessions, archives, nil, deleteErr
		}
		if deleted {
			a.resumeInflight.clear(s.ID)
			a.forgetSessionTurnGenerations(s.ID)
			sessions++
		}
	}
	for _, id := range archivedIDs {
		if err := deleteArchived(id); err != nil {
			return sessions, archives, nil, err
		}
		sessions++
	}
	detail := "purge machine: sessions=" + itoaSmall(sessions) + " archives=" + itoaSmall(archives)
	if !purgeArchives {
		detail += " (archives preserved)"
	}
	a.audit.Log(AuditEntry{
		Kind: AuditSecurityPurge, MachineID: machineID, Actor: actor, Result: "ok",
		Target: machineID, Detail: detail,
	})
	return sessions, archives, groups, nil
}

// purgeArchivesForMachines is the in-memory fallback, which has no durable tickets.
func (a *App) purgeArchivesForMachines(ctx context.Context, machineIDs []string) (int, error) {
	rows, err := a.archiveRepo.ListByMachineIDs(ctx, machineIDs, 0)
	if err != nil || len(rows) == 0 {
		return 0, err
	}
	return 0, a.storageReady()
}

var errPurgeRetry = errors.New("archive accounts changed during machine purge")

// fencePurgeArchives runs after credential removal commits. Holding all streams
// in the lineage keeps relay publication from changing the ticket inventory.
func (a *App) fencePurgeArchives(ctx context.Context, machine, actor string) (int, []machinePurgeGroup, error) {
	if err := a.storageReady(); err != nil {
		return 0, nil, err
	}
	tx, err := a.storage.db.BeginTx(ctx, &sql.TxOptions{Isolation: sql.LevelReadCommitted})
	if err != nil {
		return 0, nil, err
	}
	defer func() { _ = tx.Rollback() }()
	lineage, err := machineLineageTx(ctx, tx, machine)
	if err != nil {
		return 0, nil, err
	}
	accounts, err := purgeArchiveAccountsTx(ctx, tx, lineage)
	if err != nil {
		return 0, nil, err
	}
	selections := make(map[string][]storageSelection, len(accounts))
	for _, account := range accounts {
		if err := storageFileLock(ctx, tx, account); err != nil {
			return 0, nil, err
		}
		selections[account] = nil
	}
	streams, err := lockMachineConvStreamsTx(ctx, tx, lineage)
	if err != nil {
		return 0, nil, err
	}
	for _, sid := range streams {
		// compat: T-07
		if isConvV1Stage(sid) {
			if err := deleteConvV1Stage(ctx, tx, sid); err != nil {
				return 0, nil, err
			}
			continue
		}
		active, archived, err := convPurgeArchiveStateTx(ctx, tx, sid)
		if err != nil {
			return 0, nil, err
		}
		switch {
		case active:
			err = freezeConvStreamTx(ctx, tx, sid)
		case !archived:
			err = deleteConvStreamTx(ctx, tx, sid)
		}
		if err != nil {
			return 0, nil, err
		}
	}
	rows, err := lockMachinePurgeArchivesTx(ctx, tx, lineage)
	if err != nil {
		return 0, nil, err
	}
	count := 0
	groupCovers := map[string]bool{}
	for _, row := range rows {
		if _, locked := selections[row.AccountID]; !locked {
			return 0, nil, errPurgeRetry
		}
		covered, err := a.storage.purgeTicketCoversTx(ctx, tx, row.AccountID, row.ID, groupCovers)
		if err != nil {
			return 0, nil, err
		}
		if !covered {
			selections[row.AccountID] = append(selections[row.AccountID], storageSelection{Kind: "archive", ID: row.ID})
			count++
		}
	}
	var groups []machinePurgeGroup
	for _, account := range accounts {
		items := selections[account]
		var tickets []storageCleanup
		for start := 0; start < len(items); start += 100 {
			end := min(start+100, len(items))
			ticket, err := a.storage.previewStorageTx(ctx, tx, account, "user", actor, "purge", items[start:end], false)
			if err != nil {
				return 0, nil, err
			}
			tickets = append(tickets, ticket)
		}
		if len(tickets) == 0 {
			continue
		}
		// Each account answers its own archives once, however many tickets they took.
		if err := storageGroupPreviewsTx(ctx, tx, account, tickets); err != nil {
			return 0, nil, err
		}
		groups = append(groups, machinePurgeGroup{Owner: account, DecisionID: tickets[0].ID, Archives: len(items), ExpiresAt: tickets[0].ExpiresAt})
	}
	if err := tx.Commit(); err != nil {
		return 0, nil, err
	}
	for _, g := range groups {
		if card, err := a.storage.getStorageCleanup(ctx, g.Owner, g.DecisionID); err == nil {
			a.broadcastStorageDecision(card)
		}
	}
	return count, groups, nil
}

// machinePurgeGroup is the card one machine removal raised for an account.
type machinePurgeGroup struct {
	Owner, DecisionID string
	Archives          int
	ExpiresAt         time.Time
}

// purgeTicketCoversTx reports whether a purge ticket that will run names the
// archive. Confirmed and running tickets do. A machine removal's group ticket
// does only while confirming its whole group would pass: under the owner lock
// the caller holds, every member is locked by primary key and must be an open
// preview that passes confirmation's own checks. One member that would not
// pass leaves the whole group uncovering, as confirming it would close the
// group. groupCovers keeps each group's answer for one fence. A web or agent
// preview no longer covers and is not read under a lock: the archive joins the
// new group.
func (p *trashStore) purgeTicketCoversTx(ctx context.Context, tx *sql.Tx, owner, archiveID string, groupCovers map[string]bool) (bool, error) {
	ids, err := purgeTicketsNamingArchiveTx(ctx, tx, owner, archiveID)
	if err != nil {
		return false, err
	}
	for _, id := range ids {
		t, err := p.storageReadTicket(ctx, tx, owner, id, false)
		if err != nil {
			return false, err
		}
		if t.State == "confirmed" || t.State == "executing" {
			return true, nil
		}
		if t.State != "previewed" || t.ActorKind != "user" || t.DecisionID == "" {
			continue
		}
		covers, seen := groupCovers[t.DecisionID]
		if !seen {
			if covers, err = p.purgeGroupCoversTx(ctx, tx, owner, t.DecisionID); err != nil {
				return false, err
			}
			groupCovers[t.DecisionID] = covers
		}
		if covers {
			return true, nil
		}
	}
	return false, nil
}

// purgeGroupCoversTx reports whether confirming the group now would pass.
func (p *trashStore) purgeGroupCoversTx(ctx context.Context, tx *sql.Tx, owner, group string) (bool, error) {
	tickets, err := p.storageLockGroupMembersTx(ctx, tx, owner, group)
	var domain *storageFileError
	if errors.As(err, &domain) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	for _, t := range tickets {
		if t.State != "previewed" || p.checkKinds(t) != nil {
			return false, nil
		}
		external, _ := p.references(ctx, owner, t.Selections)
		_, stale, err := p.storagePreviewCurrentTx(ctx, tx, owner, t, external)
		if errors.As(err, &domain) || err == nil && stale != "" {
			return false, nil
		}
		if err != nil {
			return false, err
		}
	}
	return true, nil
}

// itoaSmall 小整数转字符串（审计 detail 拼装，避免引 strconv 仅为此）。
func itoaSmall(n int) string {
	if n == 0 {
		return "0"
	}
	var buf [12]byte
	i := len(buf)
	neg := n < 0
	if neg {
		n = -n
	}
	for n > 0 {
		i--
		buf[i] = byte('0' + n%10)
		n /= 10
	}
	if neg {
		i--
		buf[i] = '-'
	}
	return string(buf[i:])
}
