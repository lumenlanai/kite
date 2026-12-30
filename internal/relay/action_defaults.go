package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/go-sql-driver/mysql"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/jsonx"
	"github.com/lumenlanai/kite/kit/textx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
)

// action_defaults.go —— 账号的「行动默认设置」（UI 路插单）。
//
// 用户每开一条行动都要在页头把审批方式改成「不逐个问」、把同时路数调成自己习惯的数，这份默认替他省掉这一步：
// 新行动**第一次启动**时，按默认落成这条行动自己的设置（agent_task_concurrency 一行 + 「不逐个问」时一张授权票），
// 之后这条行动的设置与默认脱钩——改默认不回溯在跑的行动，交接 / 换主持 / 续接也不会再套一次。
//
// 谁能改（网页与 MCP 走同一个写入点 writeActionDefaults、同一张审计表）：
//   - 用户本人在网页上：两项都能改，放宽、收紧都立即生效；
//   - 智能体（set_action_defaults）：只能直接收紧——改回「逐个问」、调低同时路数。放宽（改成「不逐个问」、
//     调高同时路数）只能发起申请，落到用户的「等你决定」里；一份请求里只要有一项放宽，整份都等用户，用户本人同意才一起写
//     （同意时也走这个写入点），不同意就一项都不写。
//   写入点本身再判一次：不是用户本人却要放宽一律拒绝（defaults_cannot_widen），不靠调用方自觉。
//
// 默认授权的范围：启动那一刻账号下**自己的、在线的**机器，智能体不限，不带分档——与网页新建行动勾选
// 「不逐个问」、机器留空时同一口径（normalizeGrantSpec）。默认只存「方式 + 路数」，不存机器清单（清单会过期）。

const (
	actionApprovalAsk  = "ask"
	actionApprovalAuto = "auto"

	// grantViaDefaults：按账号默认设置在行动第一次启动时签下的票。
	grantViaDefaults = "defaults"

	errDefaultsConflict    = "defaults_conflict"
	errDefaultsCannotWiden = "defaults_cannot_widen"
)

// actionDefaults 是账号的一份默认。Revision=0 = 从没设过（取值为现行为：逐个问、10 路）。
type actionDefaults struct {
	Revision      uint64    `json:"revision"`
	ApprovalMode  string    `json:"approvalMode"`
	MaxConcurrent int       `json:"maxConcurrent"`
	UpdatedBy     string    `json:"-"`
	UpdatedAt     time.Time `json:"updatedAt,omitzero"`
	lastWriteKey  string
}

func builtinActionDefaults() actionDefaults {
	return actionDefaults{ApprovalMode: actionApprovalAsk, MaxConcurrent: actionConcurrencyDefault}
}

func validActionApprovalMode(m string) bool { return m == actionApprovalAsk || m == actionApprovalAuto }

// actionDefaultsChange 是一次修改；nil 的项保持原样。
type actionDefaultsChange struct {
	ApprovalMode  *string
	MaxConcurrent *int
}

func (ch actionDefaultsChange) empty() bool { return ch.ApprovalMode == nil && ch.MaxConcurrent == nil }

func defaultsConflictError(current uint64) error {
	return hintedError{code: errDefaultsConflict, hint: fmt.Sprintf("会话默认设置在你读取之后被改过（现在是第 %d 版）。重新用 get_action_defaults 读一遍，基于最新的再改。", current)}
}

var errDefaultsWiden = hintedError{code: errDefaultsCannotWiden, hint: "把新会话默认改成「不逐个问」或调高同时成员数会放宽用户的确认，只有用户本人能做：用 set_action_defaults 发起申请（会转成用户的一条决定），或请用户在会话页头的设置里设为默认。"}

// defaultsWidens：这次修改有没有放宽——改成「不逐个问」，或把同时路数调高。
func defaultsWidens(cur actionDefaults, ch actionDefaultsChange) bool {
	return (ch.ApprovalMode != nil && *ch.ApprovalMode == actionApprovalAuto && cur.ApprovalMode != actionApprovalAuto) ||
		(ch.MaxConcurrent != nil && *ch.MaxConcurrent > cur.MaxConcurrent)
}

// ── 存取（挂在 actionGrantStore 上，同一份 db / 内存）──────────────────────────

func (s *actionGrantStore) getDefaults(ctx context.Context, owner string) (actionDefaults, error) {
	if s == nil {
		return builtinActionDefaults(), nil
	}
	if s.db != nil {
		d := actionDefaults{}
		err := s.db.QueryRowContext(ctx, `SELECT revision, approval_mode, max_concurrent, last_write_key, updated_by, updated_at FROM account_action_defaults WHERE owner=?`, owner).
			Scan(&d.Revision, &d.ApprovalMode, &d.MaxConcurrent, &d.lastWriteKey, &d.UpdatedBy, &d.UpdatedAt)
		if errors.Is(err, sql.ErrNoRows) {
			return builtinActionDefaults(), nil
		}
		if err != nil {
			return actionDefaults{}, err
		}
		d.UpdatedAt = d.UpdatedAt.UTC()
		return d, nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if d, ok := s.defaults[owner]; ok {
		return d, nil
	}
	return builtinActionDefaults(), nil
}

var errDefaultsRevision = errors.New(errDefaultsConflict)

// putDefaults 在 expected 仍是当前版本时写入 next（Revision = expected+1）；否则 errDefaultsRevision。
func (s *actionGrantStore) putDefaults(ctx context.Context, owner string, expected uint64, next actionDefaults) error {
	if s == nil {
		return errors.New("request_unavailable")
	}
	if s.db != nil {
		var (
			res sql.Result
			err error
		)
		if expected == 0 {
			res, err = s.db.ExecContext(ctx, `INSERT INTO account_action_defaults(owner, revision, approval_mode, max_concurrent, last_write_key, updated_by, updated_at) VALUES(?,?,?,?,?,?,?)`,
				owner, next.Revision, next.ApprovalMode, next.MaxConcurrent, next.lastWriteKey, next.UpdatedBy, next.UpdatedAt)
			var me *mysql.MySQLError
			if errors.As(err, &me) && me.Number == 1062 {
				return errDefaultsRevision
			}
		} else {
			res, err = s.db.ExecContext(ctx, `UPDATE account_action_defaults SET revision=?, approval_mode=?, max_concurrent=?, last_write_key=?, updated_by=?, updated_at=? WHERE owner=? AND revision=?`,
				next.Revision, next.ApprovalMode, next.MaxConcurrent, next.lastWriteKey, next.UpdatedBy, next.UpdatedAt, owner, expected)
		}
		if err != nil {
			return err
		}
		if n, _ := res.RowsAffected(); n != 1 {
			return errDefaultsRevision
		}
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.defaults == nil {
		s.defaults = map[string]actionDefaults{}
	}
	if s.defaults[owner].Revision != expected {
		return errDefaultsRevision
	}
	s.defaults[owner] = next
	return nil
}

// setLimitIfAbsent 给一条行动写上限，已经有就不动（默认只在第一次启动时落一次）。
func (s *actionGrantStore) setLimitIfAbsent(ctx context.Context, taskID, owner string, n int, by string) error {
	if s == nil {
		return errors.New("request_unavailable")
	}
	if s.db != nil {
		_, err := s.db.ExecContext(ctx, `INSERT IGNORE INTO agent_task_concurrency(task_id, owner, max_concurrent, updated_by, updated_at) VALUES(?,?,?,?,?)`,
			taskID, owner, n, by, time.Now().UTC())
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.limits == nil {
		s.limits = map[string]int{}
	}
	if _, ok := s.limits[taskID]; !ok {
		s.limits[taskID] = n
	}
	return nil
}

// ── 写入点（网页、MCP、用户同意的申请共用）─────────────────────────────────────

// writeActionDefaults 校验、比版本、落库、记审计。byUser=false（智能体）时只许收紧，放宽一律拒绝。
// writeKey 非空时记进 last_write_key，供同键重放判断。
func (a *App) writeActionDefaults(ctx context.Context, owner, by string, byUser bool, expected uint64, ch actionDefaultsChange, writeKey string) (actionDefaults, error) {
	if a.actionGrants == nil {
		return actionDefaults{}, errors.New("request_unavailable")
	}
	if ch.empty() || (ch.ApprovalMode != nil && !validActionApprovalMode(*ch.ApprovalMode)) || (ch.MaxConcurrent != nil && !validActionConcurrency(*ch.MaxConcurrent)) {
		return actionDefaults{}, errors.New("invalid_arguments")
	}
	cur, err := a.actionGrants.getDefaults(ctx, owner)
	if err != nil {
		return actionDefaults{}, errors.New("request_unavailable")
	}
	if cur.Revision != expected {
		return actionDefaults{}, defaultsConflictError(cur.Revision)
	}
	if !byUser && defaultsWidens(cur, ch) {
		return actionDefaults{}, errDefaultsWiden
	}
	next := cur
	if ch.ApprovalMode != nil {
		next.ApprovalMode = *ch.ApprovalMode
	}
	if ch.MaxConcurrent != nil {
		next.MaxConcurrent = *ch.MaxConcurrent
	}
	next.Revision, next.UpdatedBy, next.UpdatedAt, next.lastWriteKey = expected+1, by, time.Now().UTC(), writeKey
	if err := a.actionGrants.putDefaults(ctx, owner, expected, next); err != nil {
		if errors.Is(err, errDefaultsRevision) {
			latest, _ := a.actionGrants.getDefaults(ctx, owner)
			return actionDefaults{}, defaultsConflictError(latest.Revision)
		}
		return actionDefaults{}, errors.New("request_unavailable")
	}
	a.audit.Log(AuditEntry{Kind: AuditActionGrant, Actor: owner, Result: "defaults_set",
		Detail: appAuditDetail(ctx, fmt.Sprintf("by=%s revision=%d mode=%s->%s max=%d->%d", by, next.Revision, cur.ApprovalMode, next.ApprovalMode, cur.MaxConcurrent, next.MaxConcurrent))})
	return next, nil
}

// ── 第一次启动时套用 ─────────────────────────────────────────────────────────

// applyActionDefaults 在一条行动第一次起主对话之后调用：没有上限行就写默认路数；默认是「不逐个问」、调用方没有显式
// 选过审批方式（approvalChosen=false）、且这条行动从没有过授权行（含已收回的）时，按默认范围签一张票。
// 都是「不存在才写」，重复调用不改已有设置。返回的错误给调用方如实回给发起人（行动已经起来了，不回滚）；
// 存储层的原错误包一层往上抛，出口统一经 dossierErrorCode 落码（原文进日志，不回给调用方）。
type approvalDefaultsKey struct{}

func (a *App) applyActionDefaults(ctx context.Context, t AgentTask, approvalChosen bool) error {
	if a.actionGrants == nil {
		return nil
	}
	d, frozen := ctx.Value(approvalDefaultsKey{}).(actionDefaults)
	if !frozen {
		var err error
		d, err = a.actionGrants.getDefaults(ctx, t.Owner)
		if err != nil {
			return fmt.Errorf("action defaults: read: %w", err)
		}
	}
	if d.Revision == 0 {
		return nil
	}
	if err := a.defaultsStep("limit", func() error { return a.actionGrants.setLimitIfAbsent(ctx, t.ID, t.Owner, d.MaxConcurrent, "defaults") }); err != nil {
		return fmt.Errorf("action defaults: limit: %w", err)
	}
	if d.ApprovalMode != actionApprovalAuto || approvalChosen {
		return nil
	}
	if _, exists, err := a.actionGrants.get(ctx, t.ID); err != nil {
		return fmt.Errorf("action defaults: grant: %w", err)
	} else if exists {
		return nil
	}
	var spec actionGrantSpec
	if err := a.defaultsStep("scope", func() (err error) { spec, err = a.normalizeGrantSpec(t.Owner, nil, actionGrantSpec{}); return }); err != nil {
		return err
	}
	if _, err := a.createActionGrant(ctx, t, spec, "defaults", grantViaDefaults, writeGrantFirst); err != nil && !errors.Is(err, errActionGrantChanged) {
		return err
	}
	return nil
}

// defaultsStep 跑套默认的一步；测试注入了这一步的错误时直接回它（走的仍是下面同一条出口）。
func (a *App) defaultsStep(step string, run func() error) error {
	if f := a.actionGrants.defaultsFault; f != nil {
		if err := f(step); err != nil {
			return err
		}
	}
	return run()
}

// applyActionDefaultsInto 是起行动各入口（网页新建 / 草稿启动 / 智能体新建）共用的一步：套默认，没套上时把稳定码写进
// out["defaultsError"]。码与档案接口同一套（dossierErrorCode）。这条行动此刻按什么设置在跑由
// noteActionSettingsIfDefaultsFailed 在入口写完自己的设置之后补上。
func (a *App) applyActionDefaultsInto(ctx context.Context, t AgentTask, approvalChosen bool, out map[string]any) {
	if err := a.applyActionDefaults(ctx, t, approvalChosen); err != nil {
		out["defaultsError"] = a.dossierErrorCode(err)
	}
}

// applyActionDefaultsTo：只有行动编号的入口先读出行动再套。
func (a *App) applyActionDefaultsTo(ctx context.Context, owner, taskID string, approvalChosen bool, out map[string]any) {
	if a.tasks == nil {
		return
	}
	t, found, err := a.tasks.GetTask(ctx, taskID)
	if err != nil || !found || t.Owner != owner {
		if err == nil {
			err = errActionNotFound
		}
		out["defaultsError"] = a.dossierErrorCode(err)
		return
	}
	a.applyActionDefaultsInto(ctx, t, approvalChosen, out)
}

// actionSettingsView 是一条行动此刻实际的审批方式与同时路数：默认没套上时随码一起回给发起人，让他知道按什么在跑。
type actionSettingsView struct {
	ApprovalMode  string `json:"approvalMode"`
	MaxConcurrent int    `json:"maxConcurrent"`
}

// noteActionSettingsIfDefaultsFailed：out 里有 defaultsError 时补上 defaultsEffective（读不到就不补，界面按码兜底）。
// 入口要在写完自己那份设置（例如弹框勾选的授权票）之后调用，回的才是真在跑的那一份。
func (a *App) noteActionSettingsIfDefaultsFailed(ctx context.Context, taskID string, out map[string]any) {
	if _, failed := out["defaultsError"]; !failed || a.actionGrants == nil {
		return
	}
	n, _, err := a.actionGrants.limitOf(ctx, taskID)
	if err != nil {
		return
	}
	g, exists, err := a.actionGrants.get(ctx, taskID)
	if err != nil {
		return
	}
	mode := actionApprovalAsk
	if exists && g.RevokedAt == nil {
		mode = actionApprovalAuto
	}
	out["defaultsEffective"] = actionSettingsView{ApprovalMode: mode, MaxConcurrent: n}
}

// ── 网页（用户本人）──────────────────────────────────────────────────────────

func (a *App) getActionDefaults(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	d, err := a.actionGrants.getDefaults(c.Request.Context(), actor)
	if err != nil {
		c.JSON(http.StatusServiceUnavailable, gin.H{"error": "request_unavailable"})
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(http.StatusOK, d)
}

// putActionDefaults：用户本人改默认（两项都能放宽或收紧，立即生效）。
func (a *App) putActionDefaults(c *gin.Context) {
	actor, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(http.StatusUnauthorized, gin.H{"error": "unauthorized"})
		return
	}
	if !a.requireHumanAction(c, "human_identity_required") {
		return
	}
	var req struct {
		ExpectedRevision *uint64 `json:"expectedRevision"`
		ApprovalMode     *string `json:"approvalMode"`
		MaxConcurrent    *int    `json:"maxConcurrent"`
	}
	if decodeStrictJSONBody(c, 4<<10, &req) != nil || req.ExpectedRevision == nil {
		c.JSON(http.StatusBadRequest, gin.H{"error": "invalid_arguments"})
		return
	}
	d, err := a.writeActionDefaults(c.Request.Context(), actor, "user:"+actor, true, *req.ExpectedRevision, actionDefaultsChange{ApprovalMode: req.ApprovalMode, MaxConcurrent: req.MaxConcurrent}, "")
	if err != nil {
		switch code := a.dossierErrorCode(err); code {
		case errDefaultsConflict:
			latest, _ := a.actionGrants.getDefaults(c.Request.Context(), actor)
			c.JSON(http.StatusConflict, gin.H{"error": errDefaultsConflict, "current": latest})
		case "request_unavailable":
			c.JSON(http.StatusServiceUnavailable, gin.H{"error": code})
		default:
			c.JSON(http.StatusBadRequest, gin.H{"error": code})
		}
		return
	}
	c.JSON(http.StatusOK, d)
}

// ── 智能体 ───────────────────────────────────────────────────────────────────

func (a *App) agentGetActionDefaults(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	var p struct{}
	if jsonx.DecodeStrict(raw, &p) != nil {
		return nil, errors.New("invalid_arguments")
	}
	d, err := a.actionGrants.getDefaults(ctx, c.Owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	return d, nil
}

// agentSetActionDefaults：只收紧的直接写；有一项放宽就整份转成用户的一条决定，同意前什么都不写。
// 幂等：同一个 idempotencyKey 重放——直接写过的回当时的结果（last_write_key 对得上），转成决定的回同一条决定。
func (a *App) agentSetActionDefaults(ctx context.Context, c agentCredential, raw json.RawMessage) (any, error) {
	input, err := a.consentToolInput(ctx, c, sessiontools.SetActionDefaults, raw)
	if err != nil {
		return nil, err
	}
	id, replay, err := a.lookupConsent(ctx, c, approvalDefaultsWiden, input)
	if err != nil || replay != nil {
		return replay, err
	}
	var p struct {
		ExpectedRevision *uint64 `json:"expectedRevision"`
		ApprovalMode     *string `json:"approvalMode"`
		MaxConcurrent    *int    `json:"maxConcurrent"`
	}
	if jsonx.DecodeStrict(input.Raw, &p) != nil || p.ExpectedRevision == nil || len(input.Key) > 120 {
		return nil, errors.New("invalid_arguments")
	}
	ch := actionDefaultsChange{ApprovalMode: p.ApprovalMode, MaxConcurrent: p.MaxConcurrent}
	if ch.empty() || (ch.ApprovalMode != nil && !validActionApprovalMode(*ch.ApprovalMode)) || (ch.MaxConcurrent != nil && !validActionConcurrency(*ch.MaxConcurrent)) {
		return nil, errors.New("invalid_arguments")
	}
	caller := callerSessionOf(c)
	if caller == "" {
		caller = "cred:" + c.ID
	}
	writeKey := textx.TruncRunes(caller+":"+input.Key, 191)
	decisionID := approvalDecisionID(c.Owner, caller, "defaults:"+input.Key)
	// 重放一：这个键已经转成一条给用户的决定。
	if existing, found, err := a.decisions.GetDecision(ctx, c.Owner, decisionID); err == nil && found {
		return a.defaultsApprovalResult(ctx, c.Owner, existing), nil
	}
	cur, err := a.actionGrants.getDefaults(ctx, c.Owner)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	// 重放二：这个键直接写过。
	if cur.lastWriteKey == writeKey {
		return map[string]any{"status": "updated", "replayed": true, "defaults": cur}, nil
	}
	if !defaultsWidens(cur, ch) {
		if c.App != nil && c.App.AskFirst {
			return nil, errAppMustAsk
		}
		d, err := a.writeActionDefaults(ctx, c.Owner, "agent:"+c.ID, false, *p.ExpectedRevision, ch, writeKey)
		if err != nil {
			return nil, err
		}
		return map[string]any{"status": "updated", "defaults": d}, nil
	}
	if cur.Revision != *p.ExpectedRevision {
		return nil, defaultsConflictError(cur.Revision)
	}
	// 整份申请交给用户，连同其中收紧的那一项：用户不同意时不能留下半份改动。
	payload := actionApprovalPayload{Kind: approvalDefaultsWiden, Host: callerSessionOf(c), Max: cur.MaxConcurrent, DefaultsRevision: p.ExpectedRevision}
	if ch.ApprovalMode != nil && *ch.ApprovalMode != cur.ApprovalMode {
		payload.Mode = *ch.ApprovalMode
	}
	if ch.MaxConcurrent != nil && *ch.MaxConcurrent != cur.MaxConcurrent {
		payload.From, payload.To = cur.MaxConcurrent, *ch.MaxConcurrent
	}
	ap := actionApproval{Kind: approvalDefaultsWiden, Payload: payload}
	return a.createConsent(ctx, c, id, input, ap, nil, map[string]any{"defaults": cur}, defaultsWidenQuestion(payload), "")
}

// defaultsApprovalResult 是交给智能体的返回：待用户决定 / 已有结果，附此刻的默认。
func (a *App) defaultsApprovalResult(ctx context.Context, owner string, d AgentDecision) map[string]any {
	out := map[string]any{"status": "user_decision_required", "decisionId": d.ID, "decisionStatus": d.Status, "hint": approvalWaitHint}
	if d.ExpiresAt != nil {
		out["expiresAt"] = d.ExpiresAt
	}
	if ap, ok := a.approvalOf(d.ID); ok && ap.Outcome != nil {
		out["status"], out["outcome"] = ap.Outcome.Status, ap.Outcome
	} else if d.Status != decisionPending {
		out["status"] = "settling"
	}
	if cur, err := a.actionGrants.getDefaults(ctx, owner); err == nil {
		out["defaults"] = cur
	}
	return out
}

// defaultsWidenWords 把一份默认放宽申请说成短语，例如「「不逐个问」、同时 20 路」。
func defaultsWidenWords(loc agenttext.Locale, p actionApprovalPayload) string {
	parts := []string{}
	switch p.Mode {
	case actionApprovalAuto:
		parts = append(parts, agenttext.T(loc, "answer.approval.widen_words.auto", nil))
	case actionApprovalAsk:
		parts = append(parts, agenttext.T(loc, "answer.approval.widen_words.ask", nil))
	}
	if p.To > 0 {
		parts = append(parts, agenttext.T(loc, "answer.approval.widen_members", agenttext.P{"count": p.To}))
	}
	return strings.Join(parts, agenttext.T(loc, "answer.approval.widen_sep", nil))
}

func defaultsWidenQuestion(p actionApprovalPayload) string {
	effects := []string{}
	if p.Mode == actionApprovalAuto {
		effects = append(effects, "之后新开的会话会自动按这个设置派出成员，不再逐个问你，会话结束后失效")
	}
	if p.To > 0 {
		effects = append(effects, fmt.Sprintf("新开的会话最多同时派出 %d 个成员（现在默认 %d 个成员）", p.To, p.From))
	}
	return "想把新会话的默认改成" + defaultsWidenWords(agenttext.ZH, p) + "：" + strings.Join(effects, "；") + "。同意吗？"
}

// executeDefaultsApproval 执行「用户同意放宽新行动默认」：按申请里的取值，以用户本人的身份走同一个写入点。
func (a *App) executeDefaultsApproval(ctx context.Context, d AgentDecision, ap actionApproval) actionApprovalOutcome {
	out := actionApprovalOutcome{At: time.Now().UTC()}
	ch := actionDefaultsChange{}
	if m := ap.Payload.Mode; m != "" {
		ch.ApprovalMode = &m
	}
	if n := ap.Payload.To; n > 0 {
		ch.MaxConcurrent = &n
	}
	if ap.Payload.DefaultsRevision == nil {
		out.Status, out.Code = "failed", "preview_stale"
		return out
	}
	next, err := a.writeActionDefaults(ctx, d.Owner, "user:decision:"+d.ID, true, *ap.Payload.DefaultsRevision, ch, "")
	switch {
	case err == nil:
		out.Status, out.Max = "applied", next.MaxConcurrent
	case err.Error() == errDefaultsConflict:
		out.Status, out.Code, out.Cause = "failed", "preview_stale", errDefaultsConflict
	default:
		out.Status, out.Code = "failed", approvalErrCode(err)
	}
	return out
}
