package relay

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
)

// machinePresence 由路由在服务端固定，任何外部参数都传不进来：只有网页本人（含签名 App）的
// DELETE 能用 allow_online；MCP、决策卡、合并一律是 offline_only。
type machinePresence = ext.MachinePresence

const (
	presenceOfflineOnly machinePresence = ext.PresenceOfflineOnly
	presenceAllowOnline machinePresence = ext.PresenceAllowOnline
)

var (
	errMachineTargetNotFound = ext.ErrMachineTargetNotFound
	errMachinePreviewStale   = errors.New(MachineIdentityPreviewStale)
	errMachineUnavailable    = errors.New(MachineIdentityRequestUnavailable)
)

// machineDecisionReplayError 把已执行卡存下的回执带出事务：重复确认只返回存储的结果。
type machineDecisionReplayError struct{ result string }

func (e *machineDecisionReplayError) Error() string { return "machine decision already executed" }

type machineBrief struct {
	ID       string     `json:"id"`
	Name     string     `json:"name"`
	Online   bool       `json:"online"`
	LastSeen *time.Time `json:"lastSeen,omitempty"`
}

type machineRemovalMachine struct {
	machineBrief
	PossiblyReplacedBy *machineBrief `json:"possiblyReplacedBy,omitempty"`
}

type machineRemovalCredentials struct {
	Affected    int `json:"affected"`
	WillExhaust int `json:"willExhaust"`
}

// machineRemovalPreview 是网页确认框与 mr_ 卡共用的预览；字段与网页 RemovalPreview 逐项对应。
type machineRemovalPreview struct {
	Machine      machineRemovalMachine     `json:"machine"`
	Sessions     int                       `json:"sessions"`
	Grants       int                       `json:"grants"`
	AttachGrants int                       `json:"attachGrants"`
	Credentials  machineRemovalCredentials `json:"credentials"`
	Delegations  int                       `json:"delegations"`
	PreviewHash  string                    `json:"previewHash"`
}

// previewHashOf 只覆盖会随确认而改变的事实（电脑编号与各项条数）。在线状态与最后在线时间会自己变，不进指纹。
func (p machineRemovalPreview) previewHashOf() string {
	frozen := struct {
		ID           string `json:"id"`
		Sessions     int    `json:"sessions"`
		Grants       int    `json:"grants"`
		AttachGrants int    `json:"attachGrants"`
		Affected     int    `json:"affected"`
		WillExhaust  int    `json:"willExhaust"`
		Delegations  int    `json:"delegations"`
	}{p.Machine.ID, p.Sessions, p.Grants, p.AttachGrants, p.Credentials.Affected, p.Credentials.WillExhaust, p.Delegations}
	raw, _ := json.Marshal(frozen)
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

// machineRemovalOutcome 是移除成功的回执，同时作为 mr_ 卡上存下的结果。
type machineRemovalOutcome = ext.MachineRemovalOutcome

var errContainerMachineManaged = errors.New(ContainerMachineManaged)

type machineRemovalRequest = ext.MachineRemovalRequest

// machineIdentityDB 返回身份变更使用的库；内存开发模式没有它，调用方回落到旧路径。
func (a *App) machineIdentityDB() *sql.DB {
	if a.agentAuth == nil {
		return nil
	}
	return a.agentAuth.db
}

type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

type machineStanding struct {
	rows       int // machines 行数
	total      int // 该编号的 token 行数（任何账号）
	mine       int // 本账号的 token 行数
	activeMine int // 本账号未标记 removed 的 token 行数
	foreign    int // 他人账号仍有效的 token 行数
}

// machineStandingOf 读这台电脑相对 owner 的归属。他人的电脑与不存在的电脑对外回答一致。
func machineStandingOf(ctx context.Context, q rowQuerier, owner, id string, forUpdate bool) (machineStanding, error) {
	return machineStandingCA1(ctx, q, owner, id, forUpdate)
}

// visible 报告 owner 能不能对这台电脑做身份变更。
func (s machineStanding) visible() bool {
	if s.total > 0 && s.mine == 0 {
		return false // 他人的电脑
	}
	if s.rows == 0 && s.activeMine == 0 {
		return false // 已经不存在（含重复移除）
	}
	return s.rows > 0 || s.activeMine > 0
}

func (a *App) machineBriefOf(m Machine) machineBrief {
	name := strings.TrimSpace(m.DisplayName)
	if name == "" {
		name = strings.TrimSpace(m.Hostname)
	}
	if name == "" {
		name = m.ID
	}
	brief := machineBrief{ID: m.ID, Name: name, Online: m.Online}
	if !m.LastSeen.IsZero() {
		seen := m.LastSeen.UTC()
		brief.LastSeen = &seen
	}
	return brief
}

// possiblyReplacedBy 找一台同名且在线的另一台自己的电脑：只做标注，不参与任何判定。
func (a *App) possiblyReplacedBy(owner string, target Machine) *machineBrief {
	name := strings.TrimSpace(target.Hostname)
	if name == "" {
		return nil
	}
	var best *machineBrief
	for _, other := range a.registry.List() {
		if other.ID == target.ID || !other.Online || strings.TrimSpace(other.Hostname) != name {
			continue
		}
		if o, ok, err := lookupMachineOwner(a.authn, other.ID); err != nil || !ok || o != owner {
			continue
		}
		brief := a.machineBriefOf(other)
		if best == nil || (brief.LastSeen != nil && (best.LastSeen == nil || brief.LastSeen.After(*best.LastSeen))) {
			best = &brief
		}
	}
	return best
}

// machineScopeImpact 数出这台电脑被移除时会收窄的凭据范围与派活授权。
func machineScopeImpact(ctx context.Context, db *sql.DB, owner, id string) (affected, exhaust, grants int, err error) {
	payloads, err := credentialScopePayloadsCA1(ctx, db, owner)
	if err != nil {
		return 0, 0, 0, err
	}
	for _, raw := range payloads {
		var state struct {
			Revoked bool `json:"revoked"`
		}
		if json.Unmarshal(raw, &state) == nil && state.Revoked {
			continue
		}
		scope := decodeCredentialMachines(raw)
		if scope.mode != modeListed || !hasScope(scope.ids, id) {
			continue
		}
		affected++
		if _, _, removeErr := removeMachineCredentialScope(raw, id); removeErr == nil {
			remaining := 0
			for _, other := range scope.ids {
				if other != id {
					remaining++
				}
			}
			if remaining == 0 {
				exhaust++
			}
		}
	}
	gr, err := db.QueryContext(ctx, `SELECT machines_json FROM agent_task_dispatch_grants WHERE owner=?`, owner)
	if err != nil {
		return 0, 0, 0, err
	}
	defer func() { _ = gr.Close() }()
	for gr.Next() {
		var raw []byte
		if err = gr.Scan(&raw); err != nil {
			return 0, 0, 0, err
		}
		var ids []string
		if json.Unmarshal(raw, &ids) == nil && hasScope(ids, id) {
			grants++
		}
	}
	return affected, exhaust, grants, gr.Err()
}

// buildMachineRemovalPreview 读出移除前要告诉用户的全部事实。他人的电脑与不存在的电脑一律 target_not_found。
func (a *App) buildMachineRemovalPreview(ctx context.Context, owner, id string, containerRetirement ...bool) (machineRemovalPreview, error) {
	var p machineRemovalPreview
	db := a.machineIdentityDB()
	if db == nil {
		return p, errMachineUnavailable
	}
	standing, err := machineStandingOf(ctx, db, owner, id, false)
	if err != nil {
		return p, errMachineUnavailable
	}
	if !standing.visible() {
		return p, errMachineTargetNotFound
	}
	if standing.foreign > 0 {
		return p, errRetireForeignToken
	}
	if len(containerRetirement) == 0 || !containerRetirement[0] {
		if err := a.guardContainerMachineIdentity(ctx, owner, id); err != nil {
			return p, err
		}
	}
	m, ok := a.registry.Get(id)
	if !ok {
		m = Machine{ID: id}
	}
	p.Machine.machineBrief = a.machineBriefOf(m)
	p.Machine.Online = a.hub.DaemonOnline(id)
	p.Machine.PossiblyReplacedBy = a.possiblyReplacedBy(owner, m)
	hot := a.sessions.ListByMachine(id)
	archived, err := a.sessions.repo.ListArchivedSessionIDsByMachine(id)
	if err != nil {
		return p, errMachineUnavailable
	}
	sessionIDs := make(map[string]struct{}, len(hot)+len(archived))
	for _, sess := range hot {
		sessionIDs[sess.ID] = struct{}{}
	}
	for _, sid := range archived {
		sessionIDs[sid] = struct{}{}
	}
	p.Sessions = len(sessionIDs)
	affected, exhaust, grants, err := machineScopeImpact(ctx, db, owner, id)
	if err != nil {
		return p, errMachineUnavailable
	}
	p.Credentials = machineRemovalCredentials{Affected: affected, WillExhaust: exhaust}
	p.Grants = grants
	for _, d := range a.crossAuthz.ListDelegations(owner) {
		if d.ControllerMachine != id && d.TargetMachine != id {
			continue
		}
		if d.Provenance == DelegationAttachLinked {
			p.AttachGrants++
		} else {
			p.Delegations++
		}
	}
	p.PreviewHash = p.previewHashOf()
	return p, nil
}

// removeOfflineMachine 是移除电脑的唯一执行函数：网页 DELETE、mr_ 卡确认共用。
// presence 由调用方路由固定；offline_only 遇到在线（含刚重启仍在宽限期内）回 machine_online。
func (a *App) removeOfflineMachine(ctx context.Context, req machineRemovalRequest) (machineRemovalOutcome, error) {
	var out machineRemovalOutcome
	id := strings.TrimSpace(req.MachineID)
	if a.machineIdentityDB() == nil {
		return out, errMachineUnavailable
	}
	if id == "" || strings.TrimSpace(req.Owner) == "" {
		return out, errMachineTargetNotFound
	}
	req.MachineID = id
	var offline []string
	if req.Presence == presenceOfflineOnly {
		offline = []string{id}
	}
	replay := func() (bool, error) {
		if req.CardID == "" {
			return false, nil
		}
		result, ok, err := readMachineDecisionReceipt(ctx, a.machineIdentityDB(), req.Owner, req.CardID)
		if err != nil {
			return false, errMachineUnavailable
		}
		if !ok {
			return false, nil
		}
		return true, json.Unmarshal([]byte(result), &out)
	}
	err := a.withIdentityChange([]string{id}, offline, replay, func() error {
		var changeErr error
		out, changeErr = a.removeMachineLocked(ctx, req)
		return changeErr
	})
	return out, err
}

// readMachineDecisionReceipt 读已执行卡存下的结果，不加锁；真正的并发互斥在事务里的锁卡。
func readMachineDecisionReceipt(ctx context.Context, q rowQuerier, owner, id string) (string, bool, error) {
	var status string
	var answer sql.NullString
	err := q.QueryRowContext(ctx, `SELECT status,answer FROM agent_decisions WHERE id=? AND owner=?`, id, owner).Scan(&status, &answer)
	if errors.Is(err, sql.ErrNoRows) {
		return "", false, nil
	}
	if err != nil {
		return "", false, err
	}
	if status != decisionAnswered || !answer.Valid || answer.String == "" {
		return "", false, nil
	}
	var receipt struct {
		Rejected bool `json:"rejected"`
	}
	if json.Unmarshal([]byte(answer.String), &receipt) != nil || receipt.Rejected {
		return "", false, nil
	}
	return answer.String, true, nil
}

func isMachineBusinessError(err error) bool {
	var replay *machineDecisionReplayError
	return errors.Is(err, errMachineTargetNotFound) || errors.Is(err, errRetireForeignToken) || errors.Is(err, errMachineDecisionInvalid) ||
		errors.Is(err, errMachinePreviewStale) || errors.Is(err, errIdentityMachineOnline) || errors.As(err, &replay)
}

// removeMachineLocked 在 identityMu 与机器 stripe 下执行：收尾会话 → 单一事务 → 提交后发布。
func (a *App) removeMachineLocked(ctx context.Context, req machineRemovalRequest) (machineRemovalOutcome, error) {
	var out machineRemovalOutcome
	id, owner := req.MachineID, req.Owner
	preview, err := a.buildMachineRemovalPreview(ctx, owner, id, req.ContainerRetirement)
	if err != nil {
		return out, err
	}
	if req.PreviewHash != "" && req.PreviewHash != preview.PreviewHash {
		return out, errMachinePreviewStale
	}
	out = machineRemovalOutcome{Removed: true, Sessions: preview.Sessions}
	receipt, err := json.Marshal(out)
	if err != nil {
		return machineRemovalOutcome{}, errMachineUnavailable
	}
	if req.Presence == presenceAllowOnline {
		// 先断开连接再收尾；事务提交前身份锁挡住任何新的接入。
		a.hub.CloseDaemon(id)
	}
	sessionIDs := make([]string, 0, preview.Sessions)
	for _, sess := range a.sessions.ListByMachine(id) {
		sessionIDs = append(sessionIDs, sess.ID)
	}
	archivedIDs, err := a.sessions.repo.ListArchivedSessionIDsByMachine(id)
	if err != nil {
		return machineRemovalOutcome{}, errMachineUnavailable
	}
	sessionIDs = append(sessionIDs, archivedIDs...)
	unlockSessions := a.lockSessionLifecycles(sessionIDs)
	defer unlockSessions()
	archivedIDs, err = a.sessions.repo.ListArchivedSessionIDsByMachine(id)
	if err != nil {
		return machineRemovalOutcome{}, errMachineUnavailable
	}
	endCtx, cancel := context.WithTimeout(ctx, 10*time.Second)
	prepareErr := a.prepareSessionsForPurgeLocked(endCtx, id, "machine_removed")
	cancel()
	if prepareErr != nil {
		// 收尾不在事务内：会话可能已结束而电脑还在，原有效凭据照常重连，重试可以再收。
		a.log.Warn("machine removal: session wrap-up failed", zap.String("machine", id), zap.Error(prepareErr))
		return machineRemovalOutcome{}, errMachineUnavailable
	}
	// 目标是这台电脑的未结束工单一并收掉；收不掉就不删电脑，重试时已结束的会被跳过。
	orders, orderErr := a.settleOrdersOfRemovedMachine(ctx, owner, id)
	if orderErr != nil {
		return machineRemovalOutcome{}, errMachineUnavailable
	}
	entry := AuditEntry{Kind: AuditMachineRemove, MachineID: id, Actor: owner, Target: id, Result: "ok", At: time.Now().UTC(),
		Detail: "presence=" + string(req.Presence) + " card=" + req.CardID + orders.detail()}
	txErr := a.identityPurposeTransactionCA2(ctx, entry, func(ctx context.Context, tx *sql.Tx) error {
		return a.removeMachineTx(ctx, tx, req, string(receipt))
	})
	if txErr != nil {
		var replay *machineDecisionReplayError
		if errors.As(txErr, &replay) {
			var stored machineRemovalOutcome
			if json.Unmarshal([]byte(replay.result), &stored) != nil {
				return machineRemovalOutcome{}, errMachineUnavailable
			}
			return stored, nil
		}
		if isMachineBusinessError(txErr) {
			return machineRemovalOutcome{}, txErr
		}
		// 提交结果未知时先做权威读回；关了 socket 不等于已删除。
		gone, readErr := a.machineRemovalApplied(context.Background(), owner, id)
		if readErr != nil || !gone {
			a.log.Warn("machine removal failed", zap.String("machine", id), zap.Error(txErr))
			return machineRemovalOutcome{}, errMachineUnavailable
		}
	}
	a.publishMachineRemoved(owner, id, req, archivedIDs)
	a.kickProjectsOfSettledOrders(owner, orders)
	return out, nil
}

// machineRemovalApplied 读回库里的终态：机器行没了，且没有仍有效的凭据。
func (a *App) machineRemovalApplied(ctx context.Context, owner, id string) (bool, error) {
	return readOnceCA1(ctx, "machine_tokens", func(ctx context.Context) (bool, error) { return a.machineRemovalAppliedRawCA1(ctx, owner, id) })
}

// removeMachineTx 是移除的单一事务：吊销凭据、收窄授权范围、删除各类以这台电脑为键的记录、删机器行、卡置已执行。
func (a *App) removeMachineTx(ctx context.Context, tx *sql.Tx, req machineRemovalRequest, receipt string) error {
	id, owner := req.MachineID, req.Owner
	now := time.Now().UTC()
	standing, err := machineStandingOf(ctx, tx, owner, id, true)
	if err != nil {
		return err
	}
	if !standing.visible() {
		return errMachineTargetNotFound
	}
	if standing.foreign > 0 {
		return errRetireForeignToken
	}
	if req.CardID != "" {
		card, cardErr := lockMachineDecisionTx(ctx, tx, owner, req.CardID, "mr_", now)
		if cardErr != nil {
			return cardErr
		}
		if card.executed {
			return &machineDecisionReplayError{result: card.result}
		}
	}
	if err = revokeMachineTokensTxCA1(ctx, tx, id); err != nil {
		return err
	}
	lineage, err := machineLineageTx(ctx, tx, id)
	if err != nil {
		return err
	}
	if err = keepMachineConvsTx(ctx, tx, lineage); err != nil {
		return err
	}
	if err = removeMachineScopesTx(ctx, tx, owner, id); err != nil {
		return err
	}
	if err = purgeTerminalInboxMachine(ctx, tx, id); err != nil {
		return err
	}
	if err = removeAddonTargetsForMachineTx(ctx, tx, id); err != nil {
		return err
	}
	for _, stmt := range []struct {
		query string
		args  []any
	}{
		{`DELETE FROM delegation WHERE owner=? AND (controller_machine=? OR target_machine=?)`, []any{owner, id, id}},
		{`DELETE FROM command_rule WHERE owner=? AND (origin_machine=? OR target_machine=?)`, []any{owner, id, id}},
		{machinePurposeDeleteSQLCA2, []any{owner, id}},
		{`DELETE FROM agent_say_hi_policy WHERE account_id=? AND machine_id=?`, []any{owner, id}},
		{machineDeleteSQLCA1, []any{id}},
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

// publishMachineRemoved 在提交之后（仍持有身份锁与 stripe）刷新内存视图。每一步都可重复执行。
func (a *App) publishMachineRemoved(owner, id string, req machineRemovalRequest, archivedIDs []string) {
	if cache, ok := a.authn.(*cachedAuthn); ok {
		cache.invalidate(id)
	}
	a.hub.CloseDaemon(id)
	a.forgetMachineAuthorization(owner, id)
	a.registry.Remove(id)
	a.upgradeScheduler.forget(id)
	for _, sess := range a.sessions.ListByMachine(id) {
		deleted, err := a.sessions.DeleteDurable(sess.ID)
		if err != nil {
			a.log.Warn("machine removal: session row cleanup failed", zap.String("machine", id), zap.String("session", sess.ID), zap.Error(err))
			continue
		}
		if deleted {
			a.resumeInflight.clear(sess.ID)
			a.forgetSessionTurnGenerations(sess.ID)
		}
	}
	for _, sid := range archivedIDs {
		if err := a.sessions.repo.DeleteSession(sid); err != nil {
			a.log.Warn("machine removal: archived session row cleanup failed", zap.String("machine", id), zap.String("session", sid), zap.Error(err))
		}
	}
	a.closeMachineDebugTunnels(id, "machine_removed")
	a.announceFleetChange(owner, id)
	a.queueMachineOfflineRecovery(owner, id, true)
	a.observeJourney("machine_removed", owner, id, "", "", "completed", "user_removed")
	a.audit.Log(AuditEntry{Kind: AuditSecurityPurge, MachineID: id, Actor: owner, Target: id, Result: "ok",
		Detail: "purge machine: archives preserved presence=" + string(req.Presence)})
	a.broadcastFleet()
}

// forgetMachineAuthorization 清掉内存镜像里以这台电脑为端点的委派与命令规则（库里的行已在事务内删除）。
func (a *App) forgetMachineAuthorization(owner, id string) {
	for _, d := range a.crossAuthz.ListDelegations(owner) {
		if d.ControllerMachine == id || d.TargetMachine == id {
			a.crossAuthz.RevokeDelegation(owner, d.ControllerMachine, d.TargetMachine)
		}
	}
	for _, rule := range a.crossAuthz.ListCommandRules(owner) {
		if rule.OriginMachine == id || rule.TargetMachine == id {
			a.crossAuthz.RevokeCommandRule(owner, rule.OriginMachine, rule.TargetMachine, rule.Action, rule.Command)
		}
	}
}

func (a *App) guardContainerMachineIdentity(ctx context.Context, owner, id string) error {
	containers := a.Operations()
	if containers == nil {
		return nil
	}
	v, err := containers.store.forMachine(ctx, id)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return errMachineUnavailable
	}
	if v.Owner == owner && v.Purpose == "interactive" {
		return errContainerMachineManaged
	}
	return nil
}
