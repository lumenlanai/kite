package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/textx"
)

var (
	errMachineMergeInvalidInto = errors.New(MachineIdentityMergeInvalidInto)
	errMachineAlreadyMerged    = errors.New(MachineIdentityAlreadyMerged)
)

type machineMergeCarry struct {
	Sessions     int `json:"sessions"`
	Grants       int `json:"grants"`
	Delegations  int `json:"delegations"`
	CommandRules int `json:"commandRules"`
	Credentials  int `json:"credentials"`
}

// machineMergeConflict 是两边都有、只能留一份的项：保留新电脑那一份，旧电脑那份只进审计。
type machineMergeConflict struct {
	Kind string `json:"kind"`
	Into string `json:"into"`
	From string `json:"from"`
}

// machineMergePreview 是网页确认框与 mg_ 卡共用的预览；字段与网页 MergePreview 逐项对应。
type machineMergePreview struct {
	From         machineBrief           `json:"from"`
	Into         machineBrief           `json:"into"`
	Carry        machineMergeCarry      `json:"carry"`
	AttachGrants int                    `json:"attachGrants"`
	Conflicts    []machineMergeConflict `json:"conflicts"`
	PreviewHash  string                 `json:"previewHash"`
}

func (p machineMergePreview) previewHashOf() string {
	frozen := struct {
		From         string                 `json:"from"`
		Into         string                 `json:"into"`
		Carry        machineMergeCarry      `json:"carry"`
		AttachGrants int                    `json:"attachGrants"`
		Conflicts    []machineMergeConflict `json:"conflicts"`
	}{p.From.ID, p.Into.ID, p.Carry, p.AttachGrants, p.Conflicts}
	raw, _ := json.Marshal(frozen)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type machineMergeOutcome struct {
	Merged   bool   `json:"merged"`
	Into     string `json:"into"`
	Sessions int    `json:"sessions"`
}

type machineMergeRequest struct {
	Owner       string
	From        string
	Into        string
	PreviewHash string // 空 = 不比对
	CardID      string // mg_… 卡执行时带
}

// validateMergeInto 判断 into 能不能当合并的目的地：同账号、没有停用、不是任何别名的旧编号、没有别人的有效凭据。
func validateMergeInto(ctx context.Context, q rowQuerier, owner, into string, forUpdate bool) error {
	standing, err := machineStandingOf(ctx, q, owner, into, forUpdate)
	if err != nil {
		return errMachineUnavailable
	}
	if standing.rows == 0 || standing.mine == 0 || standing.activeMine == 0 || standing.foreign > 0 {
		return errMachineMergeInvalidInto
	}
	var retired bool
	if err = q.QueryRowContext(ctx, `SELECT retired_at IS NOT NULL FROM machines WHERE id=?`, into).Scan(&retired); err != nil {
		return errMachineUnavailable
	}
	var alias int
	if err = q.QueryRowContext(ctx, `SELECT COUNT(*) FROM machine_id_aliases WHERE old_id=?`, into).Scan(&alias); err != nil {
		return errMachineUnavailable
	}
	if retired || alias > 0 {
		return errMachineMergeInvalidInto
	}
	return nil
}

func delegationExpiryText(expiry sql.NullTime) string {
	if !expiry.Valid {
		return ""
	}
	return expiry.Time.UTC().Format(time.RFC3339)
}

// mergeDelegationImpact 数出旧电脑的常设委派里有多少会搬过去、多少与新电脑上已有的重复。
func mergeDelegationImpact(ctx context.Context, db *sql.DB, owner, from, into string) (carry int, conflicts []machineMergeConflict, err error) {
	rows, err := db.QueryContext(ctx, `SELECT controller_machine,target_machine,expiry FROM delegation
		WHERE owner=? AND (controller_machine=? OR target_machine=?) AND provenance<>'attach-linked'`, owner, from, from)
	if err != nil {
		return 0, nil, err
	}
	type row struct {
		controller, target string
		expiry             sql.NullTime
	}
	var found []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.controller, &r.target, &r.expiry); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		found = append(found, r)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return 0, nil, err
	}
	if err = rows.Close(); err != nil {
		return 0, nil, err
	}
	for _, r := range found {
		controller, target := r.controller, r.target
		if controller == from {
			controller = into
		}
		if target == from {
			target = into
		}
		if controller == target {
			continue // 自己委派给自己没有意义，不搬也不算冲突
		}
		var existing sql.NullTime
		var n int
		if err = db.QueryRowContext(ctx, `SELECT COUNT(*), MAX(expiry) FROM delegation WHERE owner=? AND controller_machine=? AND target_machine=?`,
			owner, controller, target).Scan(&n, &existing); err != nil {
			return 0, nil, err
		}
		if n > 0 {
			conflicts = append(conflicts, machineMergeConflict{Kind: "delegation", Into: delegationExpiryText(existing), From: delegationExpiryText(r.expiry)})
			continue
		}
		carry++
	}
	return carry, conflicts, nil
}

// mergeCommandRuleImpact 同上，针对「这条命令一直放行」的规则。
func mergeCommandRuleImpact(ctx context.Context, db *sql.DB, owner, from, into string) (carry int, conflicts []machineMergeConflict, err error) {
	rows, err := db.QueryContext(ctx, `SELECT origin_machine,target_machine,action,command,command_sha256 FROM command_rule
		WHERE owner=? AND (origin_machine=? OR target_machine=?)`, owner, from, from)
	if err != nil {
		return 0, nil, err
	}
	type row struct{ origin, target, action, command, sum string }
	var found []row
	for rows.Next() {
		var r row
		if err = rows.Scan(&r.origin, &r.target, &r.action, &r.command, &r.sum); err != nil {
			_ = rows.Close()
			return 0, nil, err
		}
		found = append(found, r)
	}
	if err = rows.Err(); err != nil {
		_ = rows.Close()
		return 0, nil, err
	}
	if err = rows.Close(); err != nil {
		return 0, nil, err
	}
	for _, r := range found {
		origin, target := r.origin, r.target
		if origin == from {
			origin = into
		}
		if target == from {
			target = into
		}
		if origin == target {
			continue
		}
		var n int
		if err = db.QueryRowContext(ctx, `SELECT COUNT(*) FROM command_rule WHERE owner=? AND origin_machine=? AND target_machine=? AND action=? AND command_sha256=?`,
			owner, origin, target, r.action, r.sum).Scan(&n); err != nil {
			return 0, nil, err
		}
		if n > 0 {
			text := textx.TruncRunes(r.command, 80)
			conflicts = append(conflicts, machineMergeConflict{Kind: "command_rule", Into: text, From: text})
			continue
		}
		carry++
	}
	return carry, conflicts, nil
}

// buildMachineMergePreview 读出合并前要告诉用户的全部事实。旧电脑不是自己的或不存在回 target_not_found，
// 新电脑不能用回 merge_invalid_into。
func (a *App) buildMachineMergePreview(ctx context.Context, owner, from, into string) (machineMergePreview, error) {
	var p machineMergePreview
	db := a.machineIdentityDB()
	if db == nil {
		return p, errMachineUnavailable
	}
	if from == "" || into == "" {
		return p, errMachineTargetNotFound
	}
	standing, err := machineStandingOf(ctx, db, owner, from, false)
	if err != nil {
		return p, errMachineUnavailable
	}
	if !standing.visible() {
		return p, errMachineTargetNotFound
	}
	if standing.foreign > 0 {
		return p, errRetireForeignToken
	}
	if from == into {
		return p, errMachineMergeInvalidInto
	}
	if err = validateMergeInto(ctx, db, owner, into, false); err != nil {
		return p, err
	}
	if err = a.guardContainerMachineIdentity(ctx, owner, from); err != nil {
		return p, err
	}
	if err = a.guardContainerMachineIdentity(ctx, owner, into); err != nil {
		return p, err
	}
	fromMachine, ok := a.registry.Get(from)
	if !ok {
		fromMachine = Machine{ID: from}
	}
	intoMachine, ok := a.registry.Get(into)
	if !ok {
		intoMachine = Machine{ID: into}
	}
	p.From = a.machineBriefOf(fromMachine)
	p.From.Online = a.hub.DaemonOnline(from)
	p.Into = a.machineBriefOf(intoMachine)
	p.Into.Online = a.hub.DaemonOnline(into)
	p.Carry.Sessions = len(a.sessions.ListByMachine(from))
	affected, _, grants, err := machineScopeImpact(ctx, db, owner, from)
	if err != nil {
		return p, errMachineUnavailable
	}
	p.Carry.Credentials, p.Carry.Grants = affected, grants
	delegations, delegationConflicts, err := mergeDelegationImpact(ctx, db, owner, from, into)
	if err != nil {
		return p, errMachineUnavailable
	}
	rules, ruleConflicts, err := mergeCommandRuleImpact(ctx, db, owner, from, into)
	if err != nil {
		return p, errMachineUnavailable
	}
	p.Carry.Delegations, p.Carry.CommandRules = delegations, rules
	p.Conflicts = append(append([]machineMergeConflict{}, delegationConflicts...), ruleConflicts...)
	for _, d := range a.crossAuthz.ListDelegations(owner) {
		if (d.ControllerMachine == from || d.TargetMachine == from) && d.Provenance == DelegationAttachLinked {
			p.AttachGrants++
		}
	}
	p.PreviewHash = p.previewHashOf()
	return p, nil
}

// mergeDone 在离线检查之前回答「这次合并是不是已经办完了」：旧电脑的行已不在、有一条旧→X 的别名，
// 把这次请求里的新电脑按同一账号解析一跳得到 Y，X 等于 Y 就是 already_merged，否则 preview_stale。
func (a *App) mergeDone(ctx context.Context, owner, from, into string) (bool, error) {
	db := a.machineIdentityDB()
	var x string
	err := db.QueryRowContext(ctx, `SELECT new_id FROM machine_id_aliases WHERE old_id=? AND owner=?`, from, owner).Scan(&x)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, errMachineUnavailable
	}
	y := into
	err = db.QueryRowContext(ctx, `SELECT new_id FROM machine_id_aliases WHERE old_id=? AND owner=?`, into, owner).Scan(&y)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return false, errMachineUnavailable
	}
	if x == y {
		return true, errMachineAlreadyMerged
	}
	return true, errMachinePreviewStale
}

// mergeOfflineMachine 是合并旧电脑的唯一执行函数：网页 POST、mg_ 卡确认共用。旧电脑一律只认离线，新电脑可以在线。
func (a *App) mergeOfflineMachine(ctx context.Context, req machineMergeRequest) (machineMergeOutcome, error) {
	var out machineMergeOutcome
	from, into := strings.TrimSpace(req.From), strings.TrimSpace(req.Into)
	if a.machineIdentityDB() == nil {
		return out, errMachineUnavailable
	}
	if from == "" || into == "" || strings.TrimSpace(req.Owner) == "" {
		return out, errMachineTargetNotFound
	}
	req.From, req.Into = from, into
	replay := func() (bool, error) {
		if req.CardID != "" {
			result, ok, err := readMachineDecisionReceipt(ctx, a.machineIdentityDB(), req.Owner, req.CardID)
			if err != nil {
				return false, errMachineUnavailable
			}
			if !ok {
				return false, nil
			}
			return true, json.Unmarshal([]byte(result), &out)
		}
		return a.mergeDone(ctx, req.Owner, from, into)
	}
	err := a.withIdentityChange([]string{from, into}, []string{from}, replay, func() error {
		var changeErr error
		out, changeErr = a.mergeMachineLocked(ctx, req)
		return changeErr
	})
	return out, err
}

// endSessionsBeforeMerge 把旧电脑上还没结束的对话收尾（对话本身保留，之后改挂到新电脑）。可重复执行，失败可重试。
func (a *App) endSessionsBeforeMerge(ctx context.Context, from string) error {
	for _, candidate := range a.sessions.ListByMachine(from) {
		if a.resumeInflight != nil && a.resumeInflight.active(candidate.ID) {
			return fmt.Errorf("session %s is currently resuming", candidate.ID)
		}
	}
	for _, candidate := range a.sessions.ListByMachine(from) {
		sess := candidate
		if sess.EndedAt != nil {
			continue
		}
		if _, _, err := a.sessions.DoneDurable(sess.ID, "machine_merged", false); err != nil {
			return fmt.Errorf("persist session end before merge: %w", err)
		}
		current, ok := a.sessions.Get(sess.ID)
		if !ok || current.EndedAt == nil {
			return fmt.Errorf("session %s has no durable end before merge", sess.ID)
		}
		code := current.Code
		if code == "" {
			code = "machine_merged"
		}
		if err := a.finalizeAndConvergeEndedSessionLocked(ctx, sess.ID, code, "", silentFinalization); err != nil {
			return fmt.Errorf("converge session finalization before merge: %w", err)
		}
	}
	return nil
}

func (a *App) mergeMachineLocked(ctx context.Context, req machineMergeRequest) (machineMergeOutcome, error) {
	from, into, owner := req.From, req.Into, req.Owner
	preview, err := a.buildMachineMergePreview(ctx, owner, from, into)
	if err != nil {
		return machineMergeOutcome{}, err
	}
	if req.PreviewHash != "" && req.PreviewHash != preview.PreviewHash {
		return machineMergeOutcome{}, errMachinePreviewStale
	}
	out := machineMergeOutcome{Merged: true, Into: into, Sessions: preview.Carry.Sessions}
	receipt, err := json.Marshal(out)
	if err != nil {
		return machineMergeOutcome{}, errMachineUnavailable
	}
	var sessionIDs []string
	for _, sess := range a.sessions.ListByMachine(from) {
		sessionIDs = append(sessionIDs, sess.ID)
	}
	unlockSessions := a.lockSessionLifecycles(sessionIDs)
	defer unlockSessions()
	endCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	endErr := a.endSessionsBeforeMerge(endCtx, from)
	cancel()
	if endErr != nil {
		a.log.Warn("machine merge: session wrap-up failed", zap.String("machine", from), zap.Error(endErr))
		return machineMergeOutcome{}, errMachineUnavailable
	}
	detail := fmt.Sprintf("into=%s card=%s", into, req.CardID)
	for _, c := range preview.Conflicts {
		detail += fmt.Sprintf(" conflict[%s]=kept:%q dropped:%q", c.Kind, c.Into, c.From)
	}
	if preview.AttachGrants > 0 {
		detail += fmt.Sprintf(" attach_grants_withdrawn=%d", preview.AttachGrants)
	}
	entry := AuditEntry{Kind: AuditKind("machine.merge"), MachineID: from, Actor: owner, Target: into, Result: "ok", At: time.Now().UTC(), Detail: detail}
	txErr := a.sessionWritesCL.Write(ctx, func(ctx context.Context) error {
		return a.identityPurposeTransactionCA2(ctx, entry, func(ctx context.Context, tx *sql.Tx) error {
			return a.mergeMachineTx(ctx, tx, req, string(receipt))
		})
	})
	if txErr != nil {
		var replay *machineDecisionReplayError
		if errors.As(txErr, &replay) {
			var stored machineMergeOutcome
			if json.Unmarshal([]byte(replay.result), &stored) != nil {
				return machineMergeOutcome{}, errMachineUnavailable
			}
			return stored, nil
		}
		if isMachineBusinessError(txErr) || errors.Is(txErr, errMachineMergeInvalidInto) {
			return machineMergeOutcome{}, txErr
		}
		// 提交结果未知：先读回库里的终态，关了 socket 不等于已合并。
		done, readErr := a.machineMergeApplied(context.Background(), owner, from, into)
		if readErr != nil || !done {
			a.log.Warn("machine merge failed", zap.String("machine", from), zap.Error(txErr))
			return machineMergeOutcome{}, errMachineUnavailable
		}
	}
	a.publishMachineMerged(owner, from, into)
	return out, nil
}

// machineMergeApplied 读回合并是否已经落库：旧电脑的行没了，且别名指向新电脑。
func (a *App) machineMergeApplied(ctx context.Context, owner, from, into string) (bool, error) {
	var rows, alias int
	err := a.machineIdentityDB().QueryRowContext(ctx, `SELECT
		(SELECT COUNT(*) FROM machines WHERE id=?),
		(SELECT COUNT(*) FROM machine_id_aliases WHERE old_id=? AND new_id=? AND owner=?)`, from, from, into, owner).Scan(&rows, &alias)
	if err != nil {
		return false, err
	}
	return rows == 0 && alias == 1, nil
}

// mergeMachineTx 是合并的单一事务：吊销旧电脑全部凭据、搬对话与各类授权、写别名、删旧电脑行、卡置已执行。
func (a *App) mergeMachineTx(ctx context.Context, tx *sql.Tx, req machineMergeRequest, receipt string) error {
	from, into, owner := req.From, req.Into, req.Owner
	now := time.Now().UTC()
	standing, err := machineStandingOf(ctx, tx, owner, from, true)
	if err != nil {
		return err
	}
	if !standing.visible() {
		return errMachineTargetNotFound
	}
	if standing.foreign > 0 {
		return errRetireForeignToken
	}
	if err = validateMergeInto(ctx, tx, owner, into, true); err != nil {
		return err
	}
	if req.CardID != "" {
		card, cardErr := lockMachineDecisionTx(ctx, tx, owner, req.CardID, "mg_", now)
		if cardErr != nil {
			return cardErr
		}
		if card.executed {
			return &machineDecisionReplayError{result: card.result}
		}
	}
	if err = revokeMachineTokensTxCA1(ctx, tx, from); err != nil {
		return err
	}
	// 用途标签：新电脑自己没有标签时才沿用旧电脑的，有就保留新电脑的。
	intoPurposes, err := a.countMachinePurposesCA2(ctx, tx, owner, into)
	if err != nil {
		return err
	}
	if intoPurposes == 0 {
		if _, err = tx.ExecContext(ctx, machinePurposeMoveSQLCA2, into, owner, from); err != nil {
			return err
		}
	}
	if _, err = tx.ExecContext(ctx, `UPDATE sessions SET archive_machine_id=IF(archive_machine_id='', machine_id, archive_machine_id), machine_id=? WHERE machine_id=?`, into, from); err != nil {
		return err
	}
	if err = replaceMachineScopesTx(ctx, tx, owner, from, into); err != nil {
		return err
	}
	if err = mergeAddonTargetsTx(ctx, tx, from, into); err != nil {
		return err
	}
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		// 接管联动的授权随旧电脑一起撤回，不搬迁（旧电脑已离线，接管的生命周期已经结束）。
		{`DELETE FROM delegation WHERE owner=? AND provenance='attach-linked' AND (controller_machine=? OR target_machine=?)`, []any{owner, from, from}},
		// 常设委派 / 命令规则：能搬就搬，与新电脑重复的保留新电脑那份，旧电脑那份随后删除。
		{`UPDATE IGNORE delegation SET controller_machine=? WHERE owner=? AND controller_machine=?`, []any{into, owner, from}},
		{`UPDATE IGNORE delegation SET target_machine=? WHERE owner=? AND target_machine=?`, []any{into, owner, from}},
		{`DELETE FROM delegation WHERE owner=? AND (controller_machine=? OR target_machine=? OR (controller_machine=? AND target_machine=?))`, []any{owner, from, from, into, into}},
		{`UPDATE IGNORE command_rule SET origin_machine=? WHERE owner=? AND origin_machine=?`, []any{into, owner, from}},
		{`UPDATE IGNORE command_rule SET target_machine=? WHERE owner=? AND target_machine=?`, []any{into, owner, from}},
		{`DELETE FROM command_rule WHERE owner=? AND (origin_machine=? OR target_machine=? OR (origin_machine=? AND target_machine=?))`, []any{owner, from, from, into, into}},
		{`UPDATE agent_task_members SET machine_id=? WHERE owner=? AND machine_id=? AND ended_at IS NULL`, []any{into, owner, from}},
		{`UPDATE action_member_reservations SET machine_id=? WHERE owner=? AND machine_id=? AND settled_at IS NULL`, []any{into, owner, from}},
		{machinePurposeDeleteSQLCA2, []any{owner, from}},
		{`DELETE FROM agent_say_hi_policy WHERE account_id=? AND machine_id=?`, []any{owner, from}},
		{`INSERT INTO machine_id_aliases (old_id, new_id, owner, decision_id, created_at) VALUES (?,?,?,?,?)`, []any{from, into, owner, mergeAliasDecisionID(req), now}},
		{`UPDATE machine_id_aliases SET new_id=? WHERE new_id=? AND owner=?`, []any{into, from, owner}},
		{`DELETE FROM machines WHERE id=?`, []any{from}},
	} {
		if _, err = tx.ExecContext(ctx, stmt.query, stmt.args...); err != nil {
			return err
		}
	}
	if req.CardID != "" {
		return executeMachineDecisionTx(ctx, tx, owner, req.CardID, receipt, now)
	}
	return nil
}

func mergeAliasDecisionID(req machineMergeRequest) string {
	if req.CardID != "" {
		return req.CardID
	}
	return "web"
}

// publishMachineMerged 在提交之后（仍持有身份锁与 stripe）刷新内存视图。每一步都可重复执行。
func (a *App) publishMachineMerged(owner, from, into string) {
	if cache, ok := a.authn.(*cachedAuthn); ok {
		cache.invalidate(from)
		cache.invalidate(into)
	}
	a.hub.CloseDaemon(from)
	go a.dispatchWaitingTargets(a.backgroundParent(), into)
	a.rekeyMachineAuthorization(owner, from, into)
	a.sessions.RebindMachine(from, into)
	a.registry.Remove(from)
	a.upgradeScheduler.forget(from)
	a.closeMachineDebugTunnels(from, "machine_merged")
	a.announceFleetChange(owner, from)
	a.observeJourney("machine_merged", owner, from, "", "", "completed", "user_merged")
	a.broadcastFleet()
}

// rekeyMachineAuthorization 把内存里旧电脑的常设委派与命令规则改键到新电脑（库里的行已在事务内处理）。
// 接管联动的授权直接撤回，不搬；与新电脑重复的保留新电脑那份。
func (a *App) rekeyMachineAuthorization(owner, from, into string) {
	existing := map[[2]string]bool{}
	for _, d := range a.crossAuthz.ListDelegations(owner) {
		existing[[2]string{d.ControllerMachine, d.TargetMachine}] = true
	}
	for _, d := range a.crossAuthz.ListDelegations(owner) {
		if d.ControllerMachine != from && d.TargetMachine != from {
			continue
		}
		a.crossAuthz.RevokeDelegation(owner, d.ControllerMachine, d.TargetMachine)
		if d.Provenance == DelegationAttachLinked {
			continue
		}
		moved := d
		if moved.ControllerMachine == from {
			moved.ControllerMachine = into
		}
		if moved.TargetMachine == from {
			moved.TargetMachine = into
		}
		if moved.ControllerMachine == moved.TargetMachine || existing[[2]string{moved.ControllerMachine, moved.TargetMachine}] {
			continue
		}
		a.crossAuthz.AddDelegation(moved)
		existing[[2]string{moved.ControllerMachine, moved.TargetMachine}] = true
	}
	type ruleKey struct{ origin, target, action, command string }
	seen := map[ruleKey]bool{}
	for _, r := range a.crossAuthz.ListCommandRules(owner) {
		seen[ruleKey{r.OriginMachine, r.TargetMachine, r.Action, r.Command}] = true
	}
	for _, r := range a.crossAuthz.ListCommandRules(owner) {
		if r.OriginMachine != from && r.TargetMachine != from {
			continue
		}
		a.crossAuthz.RevokeCommandRule(owner, r.OriginMachine, r.TargetMachine, r.Action, r.Command)
		moved := r
		if moved.OriginMachine == from {
			moved.OriginMachine = into
		}
		if moved.TargetMachine == from {
			moved.TargetMachine = into
		}
		key := ruleKey{moved.OriginMachine, moved.TargetMachine, moved.Action, moved.Command}
		if moved.OriginMachine == moved.TargetMachine || seen[key] {
			continue
		}
		a.crossAuthz.AddCommandRule(moved)
		seen[key] = true
	}
}
