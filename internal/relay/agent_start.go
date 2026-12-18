package relay

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"time"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

type agentStartPreview struct {
	AppReplay   *appLaunchReplay `json:"appReplay,omitempty"`
	Desktop     json.RawMessage  `json:"desktop,omitempty"`
	Credential  string           `json:"credential"`
	Expires     time.Time        `json:"expires"`
	RetainUntil *time.Time       `json:"retainUntil,omitempty"`
	Args        sessionToolArgs  `json:"args"`
	// Tool 是这份预览要确认的工具（关闭 / 移除会话也走同一张预览表）。
	// 空 = 起会话（存下的旧预览没有这个字段，语义不变）。
	Tool    string       `json:"tool,omitempty"`
	TaskEnd *taskEndSpec `json:"taskEnd,omitempty"` // Web confirmation freezes this form.
	// Resolved 是 start_companion 预览时按派活分档解析出的生效配置（确认结果据此回显来源）。
	Resolved *dispatchEffective `json:"resolved,omitempty"`
	// ActionDossier 是行动代号工具（牵线 J3）预览下来、确认时原样执行的那次操作。
	ActionDossier *actionDossierPreview `json:"actionDossier,omitempty"`
	// ClaimedAt / Result：确认票的原子消费与结果。确认先查 Result（有就原样回，哪怕已过期），
	// 再判过期，再原子占位（ClaimedAt 从无到有只成功一次）；执行完把结果写回同一行——relay 重启后同票再确认也不会重复创建。
	ClaimedAt *time.Time      `json:"claimedAt,omitempty"`
	Result    json.RawMessage `json:"result,omitempty"`
}

// agentPreviewResultTTL：写了结果的确认票保留多久（这段时间里同票再确认回同一个结果）。
const agentPreviewResultTTL = ext.AgentPreviewResultTTL

var errPreviewInProgress = errors.New("confirmation_in_progress")

// claimAgentPreview 原子占位：只有第一个把 claimedAt 从无写成有的调用返回 true。
func (a *App) claimAgentPreview(ctx context.Context, key string) (bool, error) {
	now := a.agentAuth.now().UTC()
	if a.agentAuth.db != nil {
		res, err := a.agentAuth.db.ExecContext(ctx, `UPDATE agent_start_previews SET payload=JSON_SET(payload, '$.claimedAt', ?)
			WHERE token_hash=? AND JSON_EXTRACT(payload, '$.claimedAt') IS NULL`, now.Format(time.RFC3339Nano), key)
		if err != nil {
			return false, err
		}
		n, _ := res.RowsAffected()
		return n == 1, nil
	}
	a.agentAuth.mu.Lock()
	defer a.agentAuth.mu.Unlock()
	p, ok := a.agentAuth.previews[key]
	if !ok || p.ClaimedAt != nil {
		return false, nil
	}
	p.ClaimedAt = &now
	a.agentAuth.previews[key] = p
	return true, nil
}

// releaseAgentPreview 执行失败时放开占位，让用户同一张票还能再试一次（失败发生在任何东西被创建之前）。
func (a *App) releaseAgentPreview(ctx context.Context, key string) {
	if a.agentAuth.db != nil {
		_, _ = a.agentAuth.db.ExecContext(ctx, `UPDATE agent_start_previews SET payload=JSON_REMOVE(payload, '$.claimedAt')
			WHERE token_hash=? AND JSON_EXTRACT(payload, '$.result') IS NULL`, key)
		return
	}
	a.agentAuth.mu.Lock()
	defer a.agentAuth.mu.Unlock()
	if p, ok := a.agentAuth.previews[key]; ok && len(p.Result) == 0 {
		p.ClaimedAt = nil
		a.agentAuth.previews[key] = p
	}
}

// storeAgentPreviewResult 把结果写回同一行，并把这一行的保留期延到 agentPreviewResultTTL。
func (a *App) storeAgentPreviewResult(ctx context.Context, key string, result json.RawMessage) error {
	expires := a.agentAuth.now().Add(agentPreviewResultTTL)
	if a.agentAuth.db != nil {
		_, err := a.agentAuth.db.ExecContext(ctx, `UPDATE agent_start_previews SET payload=JSON_SET(payload, '$.result', CAST(? AS JSON)), expires_at=?
			WHERE token_hash=?`, string(result), expires, key)
		return err
	}
	a.agentAuth.mu.Lock()
	defer a.agentAuth.mu.Unlock()
	if p, ok := a.agentAuth.previews[key]; ok {
		p.Result = append(json.RawMessage(nil), result...)
		p.Expires = expires
		a.agentAuth.previews[key] = p
	}
	return nil
}

// confirmAgentPreviewOnce 是「凭确认票执行、确认幂等」的唯一实现（新建行动两件工具用）。
func (a *App) confirmAgentPreviewOnce(ctx context.Context, subject, token, tool string,
	run func(key string, preview agentStartPreview) (any, error)) (any, error) {
	key := digest.SHA256Hex(token)
	preview, err := a.loadAgentPreview(ctx, key)
	if err != nil || preview.Tool != tool || preview.Credential != subject {
		return nil, errors.New("invalid_confirmation")
	}
	if len(preview.Result) > 0 {
		return decodePreviewResult(preview.Result)
	}
	if !a.agentAuth.now().Before(preview.Expires) {
		return nil, errors.New("invalid_confirmation")
	}
	claimed, err := a.claimAgentPreview(ctx, key)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	if !claimed {
		if again, loadErr := a.loadAgentPreview(ctx, key); loadErr == nil && len(again.Result) > 0 {
			return decodePreviewResult(again.Result)
		}
		return nil, errPreviewInProgress
	}
	out, err := run(key, preview)
	if err != nil {
		a.releaseAgentPreview(ctx, key)
		return nil, err
	}
	encoded, _ := json.Marshal(out)
	if storeErr := a.storeAgentPreviewResult(ctx, key, encoded); storeErr != nil {
		a.log.Warn("relay: 确认结果落库失败，同票再确认将回 confirmation_in_progress")
	}
	return out, nil
}

func decodePreviewResult(raw json.RawMessage) (any, error) {
	var out map[string]any
	if json.Unmarshal(raw, &out) != nil {
		return nil, errors.New("request_unavailable")
	}
	return out, nil
}

// loadAgentPreview / storeAgentPreview 是预览表的唯一读写处（有库落库、无库落内存，5 分钟过期）。
func (a *App) loadAgentPreview(ctx context.Context, key string) (agentStartPreview, error) {
	var preview agentStartPreview
	if a.agentAuth.db != nil {
		var data []byte
		if err := a.agentAuth.db.QueryRowContext(ctx, `SELECT payload FROM agent_start_previews WHERE token_hash=?`, key).Scan(&data); err != nil {
			return preview, err
		}
		if err := json.Unmarshal(data, &preview); err != nil {
			return preview, err
		}
		return preview, nil
	}
	a.agentAuth.mu.Lock()
	defer a.agentAuth.mu.Unlock()
	found, ok := a.agentAuth.previews[key]
	if !ok {
		return preview, errors.New("not_found")
	}
	return found, nil
}

func (a *App) storeAgentPreview(ctx context.Context, key string, preview agentStartPreview) error {
	data, _ := json.Marshal(preview)
	retention := preview.Expires
	if preview.RetainUntil != nil && preview.RetainUntil.After(retention) {
		retention = *preview.RetainUntil
	}
	if a.agentAuth.db != nil {
		_, err := a.agentAuth.db.ExecContext(ctx, `DELETE FROM agent_start_previews WHERE expires_at < ? LIMIT 100`, a.agentAuth.now())
		if err == nil {
			_, err = a.agentAuth.db.ExecContext(ctx, `INSERT INTO agent_start_previews(token_hash,payload,expires_at) VALUES(?,?,?)`, key, data, retention)
		}
		return err
	}
	a.agentAuth.mu.Lock()
	defer a.agentAuth.mu.Unlock()
	for k, v := range a.agentAuth.previews {
		retention := v.Expires
		if v.RetainUntil != nil && v.RetainUntil.After(retention) {
			retention = *v.RetainUntil
		}
		if !a.agentAuth.now().Before(retention) {
			delete(a.agentAuth.previews, k)
		}
	}
	if len(a.agentAuth.previews) >= 10000 {
		return errors.New("preview_unavailable")
	}
	a.agentAuth.previews[key] = preview
	return nil
}

// The immutable preview binds every argument to one credential. The existing
// durable command journal claims the resulting key before any dispatch.
func (a *App) agentStart(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	ctx = withStartCallerFacts(ctx)
	input, err := a.consentToolInput(ctx, c, sessiontools.Start, raw)
	if err != nil {
		return nil, err
	}
	t, inAction, callerErr := a.startCaller(ctx, c)
	if callerErr != nil {
		return nil, callerErr
	}
	kind := approvalSessionStart
	if inAction {
		kind = approvalStartMember
	}
	id, replay, err := a.lookupConsent(ctx, c, kind, input)
	if err != nil || replay != nil {
		return replay, err
	}
	ctx = context.WithValue(ctx, startConsentKey{}, startConsent{id: id, input: input})
	p, err := decodeSessionToolArgs(input.Raw)
	if err != nil {
		return nil, err
	}
	p.Key = input.Key
	ctx, err = a.resolveContainerMachineStart(withSessionToolAgent(ctx, c), c.Owner, &p)
	if err != nil {
		return nil, err
	}
	if p.Standalone && strings.TrimSpace(p.ContainerID) != "" {
		return nil, hintedError{code: "standalone_container_conflict", hint: `start_session({"standalone":true})`}
	}
	if err := a.prepareAgentContainerStart(ctx, c, &p); err != nil {
		return nil, err
	}
	p.LaneSnapshot = nil // Preview snapshots are authored here, never trusted from tool arguments.
	orig := dispatchRequest{}
	eff := dispatchEffective{Agent: p.Agent, TierFallback: p.tierFallback}
	if p.ContainerID == "" {
		p.MachineID, _ = a.resolveTargetAlias(c.Owner, p.MachineID) // 已合并掉的旧电脑 → 新电脑，先于一切校验
		if !a.agentMachineAllowed(c, p.MachineID) {
			return nil, errors.New("machine_denied")
		}
		// 设备类型：环境机 / 生产机不开新会话，预览就说清，不让用户去确认一个注定被拒的派发。
		if code, msg := a.machinePurposeGate(p.MachineID); code != "" {
			return nil, hintedError{code: code, hint: msg}
		}
		// lane 在预览阶段就核：不是代号行动的主持用 lane，当场拒，不让用户去确认一个注定失败的派发。
		if p.Standalone && strings.TrimSpace(p.Lane) != "" {
			return nil, hintedError{code: "standalone_lane_conflict", hint: `start_session({"standalone":true})`}
		}
		if !p.Standalone {
			if err := a.checkStartLane(ctx, c, &p); err != nil {
				return nil, err
			}
		}
		p.Workspace = a.withDefaultWorkspace(p.MachineID, p.Workspace)
		if p.Workspace == "" {
			return nil, errors.New("invalid_arguments")
		}
		// 派活分档（牵线 H-2）：显式 > 点名的分档 > 账号默认档位 > 智能体默认；补全在预览时做完，确认执行的就是预览里的取值。
		orig = dispatchRequest{Tier: p.Tier, Agent: p.Agent, Model: p.Model, Effort: p.Effort}
		eff, err = a.resolveDispatch(ctx, c.Owner, p.MachineID, orig)
		if err != nil {
			return nil, err
		}
		p.Agent, p.Model, p.Effort, p.Tier = eff.Agent, eff.Model, eff.Effort, ""
		if p.Agent == "" {
			return nil, errors.New("invalid_arguments")
		}
		// 模型在预览时就判：错的模型 / 机器需要更新当场说清，不占预览票、不让人确认一个注定失败的请求。
		p.Model = strings.TrimSpace(p.Model)
		if err := a.requireAgentReadiness(ctx, p.MachineID, p.Agent); err != nil {
			return nil, err
		}
		if code := a.checkSessionModel(ctx, p.MachineID, p.Agent, p.Model); code != "" {
			return nil, modelRejection(code)
		}
		p.Effort = strings.TrimSpace(p.Effort)
		if err := a.checkSessionEffort(ctx, p.MachineID, p.Agent, p.Model, p.Effort); err != nil {
			return nil, err
		}
	} else {
		if p.MachineID == "" {
			if len(c.Machines) > 0 || c.MachineMode == machineModeExhausted {
				return nil, errors.New("machine_denied")
			}
		} else if !a.agentMachineAllowed(c, p.MachineID) {
			return nil, errors.New("machine_denied")
		}
		if err := a.checkStartLane(ctx, c, &p); err != nil {
			return nil, err
		}
	}
	// 行动的主对话：先判「最多同时几路」，再判审批方式；不走下面的预览 / 确认票。
	if code := a.checkAgentLaunch(c.Owner, p.MachineID, p.Agent, inAction && !p.Standalone, true); code != "" {
		if hint := shellDenialMessage(code, agenttext.ZH); hint != "" {
			return nil, hintedError{code: code, hint: hint}
		}
		return nil, errors.New(code)
	}
	if inAction {
		var res any
		var err error
		if p.Standalone {
			res, err = a.agentStartStandaloneFromHost(ctx, c, t, p, eff, orig)
		} else {
			res, err = a.agentStartInAction(ctx, c, t, p, eff, orig)
		}
		if err == nil {
			if receipt, ok := res.(map[string]any); ok && eff.TierFallback != nil {
				receipt["tierFallback"] = eff.TierFallback
			}
			res = a.withPeakHoursNotice(res, eff.Agent)
		}
		return res, err
	}
	limit, _, denied := a.gateProvider().Concurrency(ctx, c.Owner, ext.GateDispatchPreview)
	if denied != nil {
		return nil, errors.New(denied.Code)
	}
	running, err := a.runningSessionCountForActorChecked(c.Owner)
	if err != nil {
		return nil, errors.New("quota_unavailable")
	}
	remaining, unlimited := concurrentSlots(limit, running)
	out := map[string]any{"machineId": p.MachineID, "agent": p.Agent, "workspace": p.Workspace, "concurrentSlotsRequired": 1, "concurrentSlotsRemaining": remaining}
	if p.ContainerID != "" {
		v, err := a.Operations().store.get(ctx, c.Owner, p.ContainerID)
		if err != nil {
			return nil, err
		}
		out["container"] = containerWireState(v, 0)
		if provider := a.containerRuntimeProvider; provider != nil {
			out["container"], err = provider.State(ctx, v)
			if err != nil {
				return nil, err
			}
			provider.AddStartDetails(out)
		}
	}
	if p.Standalone {
		out["standalone"] = true
	}
	if unlimited {
		// 不限：剩余名额没有数，用 null 表达，并明说不限（有限档不出现这个字段）。
		out["concurrentSlotsUnlimited"] = true
	}
	if goal := cleanGoal(p.Goal); goal != "" {
		out["goal"] = goal
	}
	if ref := strings.TrimSpace(p.Ref); ref != "" {
		out["ref"] = ref
	}
	out["notifyDispatcher"] = p.NotifyDispatcher == nil || *p.NotifyDispatcher
	// 将使用的模型：空串 = 该机该智能体的默认（行为与不带 model 完全一致）。
	out["model"] = p.Model
	out["modelIsDefault"] = p.Model == ""
	// 将使用的思考深度：空串 = 该机该智能体自己的默认设置（云鸢不改它）。
	out["effort"] = p.Effort
	out["effortIsDefault"] = p.Effort == ""
	// 生效配置与它的来源（explicit = 请求里自己写的，tier = 点名的分档，default = 账号默认档位或智能体默认）。
	out["effective"] = eff
	if eff.TierFallback != nil {
		out["tierFallback"] = eff.TierFallback
	}
	// 目标电脑的接入程序还没更新：在它上面起的会话看不到新工具。预览里就说，别等起来之后才发现。
	if notice := a.machineUpdateNotice(p.MachineID); notice != nil {
		out["machineUpdateNeeded"] = notice
	}
	p.Key = ""
	ap := actionApproval{Kind: approvalSessionStart, Payload: actionApprovalPayload{
		Kind: approvalSessionStart, Subject: cleanGoal(p.Goal), MachineIDs: []string{p.MachineID},
	}}
	return a.createConsent(ctx, c, id, input, ap, frozenSessionStart{Args: p, Effective: eff}, a.withPeakHoursNotice(out, eff.Agent),
		approvalAsk(approvalSessionStart, "", agenttext.P{"machine": a.machineNameOnly(p.MachineID), "agent": p.Agent}), p.Workspace)
}

const approvalSessionStart = "session_start"

// frozenSessionStart：卡上冻结的起对话参数，连同发起时解析出的生效配置（来源是显式还是分档），执行时原样带上。
type frozenSessionStart struct {
	Args      sessionToolArgs   `json:"args"`
	Effective dispatchEffective `json:"effective"`
}

type startConsentKey struct{}

type startConsent struct {
	id    string
	input consentInput
}

func (a *App) executeSessionStartApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	frozen, err := decodeFrozenApproval[frozenSessionStart](ap)
	if err != nil {
		return approvalFailure(err), true
	}
	args := frozen.Args
	args.Key = "approval-start:" + d.ID
	initiator := ap.Payload.Initiator
	ctx = withDispatchResolved(withSessionToolAgent(ctx, agentCredential{ID: initiator.ID, Owner: d.Owner, Machines: initiator.Machines}))
	if frozen.Effective.Source != "" {
		ctx = withDispatchEffective(ctx, frozen.Effective)
	}
	out, err := a.sessionCommands.run(ctx, d.Owner, sessiontools.Start, args, func() (any, error) {
		return a.executeSessionToolWrite(ctx, d.Owner, sessiontools.Start, args)
	})
	if err != nil {
		if approvalErrCode(err) == codeCommandInProgress {
			return actionApprovalOutcome{}, false
		}
		return approvalFailure(err), true
	}
	result := decodeJournalResult(out)
	switch result["status"] {
	case "started":
		sessionID, _ := result["sessionId"].(string)
		return actionApprovalOutcome{Status: "started", SessionID: sessionID}, true
	case "dispatch_unconfirmed":
		return actionApprovalOutcome{}, false
	}
	if started, _ := result["containerStarting"].(bool); started {
		return actionApprovalOutcome{Status: "started"}, true
	}
	return approvalFailure(errors.New("request_unavailable")), true
}

func (a *App) reconcileSessionStartApproval(ctx context.Context, d AgentDecision, ap actionApproval) (actionApprovalOutcome, bool) {
	key := "approval-start:" + d.ID
	sid := sessionCommandSessionID(d.Owner, key)
	if exists, running := a.sessionRowState(ctx, sid); exists {
		if running {
			return actionApprovalOutcome{Status: "started", SessionID: sid}, true
		}
		return approvalFailure(errors.New("session_ended")), true
	}
	record, found, err := a.sessionCommands.lookup(ctx, sessionCommandID(d.Owner, key))
	if err != nil || !found || record.Error == "" {
		return actionApprovalOutcome{}, false
	}
	return approvalFailure(record.toolError()), true
}

// storeAppLaunchPreview commits both preview tickets and the draft's quota transition.
func (s *agentAuthStore) storeAppLaunchPreview(ctx context.Context, credential agentCredential, alias, token string, preview, replay agentStartPreview, retention time.Time) error {
	if _, err := s.db.ExecContext(ctx, `DELETE FROM agent_start_previews WHERE expires_at < ? LIMIT 100`, s.now()); err != nil {
		return err
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := activateAppLaunchDraftCA2(ctx, tx, credential.Owner, credential.ClientID, preview.ActionDossier.TaskID); err != nil {
		return err
	}
	rows := []struct {
		key     string
		preview agentStartPreview
	}{{digest.SHA256Hex(token), preview}}
	if alias != "" {
		rows = append(rows, struct {
			key     string
			preview agentStartPreview
		}{alias, replay})
	}
	for _, row := range rows {
		data, err := json.Marshal(row.preview)
		if err != nil {
			return err
		}
		if _, err := tx.ExecContext(ctx, `INSERT INTO agent_start_previews(token_hash,payload,expires_at) VALUES(?,?,?)`, row.key, data, retention); err != nil {
			return err
		}
	}
	return tx.Commit()
}
