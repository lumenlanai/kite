package relay

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/base32"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const opsDecisionPrefix = "mx_"

const opsAlphabet = "0123456789ABCDEFGHJKMNPQRSTVWXYZ"

func newOpsID(now time.Time) string {
	var stamp [10]byte
	millis := uint64(now.UnixMilli())
	for i := len(stamp) - 1; i >= 0; i-- {
		stamp[i] = opsAlphabet[millis&31]
		millis >>= 5
	}
	var entropy [10]byte
	_, _ = rand.Read(entropy[:])
	return "oc_" + string(stamp[:]) + base32.NewEncoding(opsAlphabet).WithPadding(base32.NoPadding).EncodeToString(entropy[:])
}

func (a *App) opsEdition() ext.OpsEdition {
	return installedProvider[ext.OpsEdition](a.plugins, nil)
}

func (a *App) opsCalls() opsCallStore { return opsCallStore{db: a.mcp.store.db} }

func opsRisk(tool mcpCatalogTool) string {
	if tool.Risk != "" {
		return tool.Risk
	}
	if tool.ReadOnly {
		return "read"
	}
	return "unrated"
}

func (a *App) opsToolInternal(service mcpService, tool string) bool {
	return service.AddonInstallID != "" && a.addonToolInternal(a.backgroundParent(), service, tool)
}

type opsVerdict uint8

const (
	opsRun opsVerdict = iota
	opsAsk
	opsDeny
)

func opsPolicyFor(svc mcpService, tool mcpCatalogTool) string {
	policy := svc.Policy
	if policy == (wire.OpsPolicy{}) {
		policy = defaultOpsPolicy()
	}
	switch opsRisk(tool) {
	case "read":
		return policy.Read
	case "write":
		if tool.WriteMode != "" && policy.Write != "off" {
			return tool.WriteMode
		}
		return policy.Write
	case "cost":
		return policy.Cost
	case "delete":
		return opsDeleteMode(policy.Delete)
	default:
		return policy.Unrated
	}
}

// Catalog confirmation rules apply even when a stored tool row predates them.
func (a *App) opsCurrentToolRisk(svc mcpService, tool mcpCatalogTool) mcpCatalogTool {
	if svc.AddonInstallID != "" {
		return a.addonToolRisk(a.backgroundParent(), svc, tool)
	}
	return tool
}

func opsGate(svc mcpService, tool mcpCatalogTool, via string, attended, agent bool) opsVerdict {
	mode := opsPolicyFor(svc, tool)
	if agent && mode == "off" {
		return opsDeny
	}
	switch opsRisk(tool) {
	case "read":
		return opsRun
	case "write":
		if via == "web" {
			return opsRun
		}
		if via == "external" || via == "team_member" || !attended || mode == "ask" {
			return opsAsk
		}
		return opsRun
	default:
		return opsAsk
	}
}

func normalizedOpsArgs(raw json.RawMessage) (json.RawMessage, error) {
	if len(raw) == 0 {
		return json.RawMessage("{}"), nil
	}
	if len(raw) > 64<<10 || !json.Valid(raw) {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	decoder := json.NewDecoder(bytes.NewReader(raw))
	decoder.UseNumber()
	var value map[string]any
	if err := decoder.Decode(&value); err != nil || value == nil {
		return nil, mcpFailure("mcp_input_invalid", "")
	}
	return json.Marshal(value)
}

func opsDigest(values ...[]byte) string {
	hash := sha256.New()
	for _, value := range values {
		fmt.Fprintf(hash, "%d:", len(value))
		_, _ = hash.Write(value)
	}
	return hex.EncodeToString(hash.Sum(nil))
}

// opsBotSessionPrefix 标出自动化提的运维调用：session_id = 前缀 + 运行号，via 照常是 session。
const opsBotSessionPrefix = "bot:"

// opsBotRunID 是认自动化调用的唯一判据：session_id 带自动化前缀时返回运行号。
func opsBotRunID(sessionID string) (string, bool) {
	return strings.CutPrefix(sessionID, opsBotSessionPrefix)
}

func newOpsCall(member, session, action, via string, args json.RawMessage) opsCall {
	now := time.Now()
	return opsCall{
		ID: newOpsID(now), Owner: member, Member: member, Scope: "user", ScopeID: member,
		Risk: "unrated", Via: via, SessionID: session, ActionID: action,
		ArgsSHA: opsDigest(args), CreatedAt: now.UnixMilli(),
	}
}

func (call *opsCall) setTool(svc mcpService, tool mcpCatalogTool, args json.RawMessage) {
	call.ServiceID, call.Tool, call.Risk, call.ArgsSHA = svc.ID, tool.Name, opsRisk(tool), opsDigest(args)
	if svc.Scope != "" {
		call.Scope, call.ScopeID = svc.Scope, svc.ScopeID
	}
}

func (call *opsCall) savePreview(preview opsStoredPreview) {
	call.Preview, _ = json.Marshal(preview)
}

func (a *App) opsCredentialContext(ctx context.Context, svc mcpService, id string) context.Context {
	return a.secretCredentialContext(ctx, svc, "", id)
}

// secretCredentialContext tells the edition's custody which call reads a key and
// what shape the connection method expects.
func (a *App) secretCredentialContext(ctx context.Context, svc mcpService, methodID, callID string) context.Context {
	return ext.WithOpsCredentialUse(ctx, ext.OpsCredentialUse{CallID: callID, Spec: a.secretCredentialSpec(ctx, svc, methodID)})
}

// secretCredentialSpec is empty for a service that declares no key shape. A
// connection that recorded no method, on a plugin with several, is an older ops
// connection and keeps the catalog entry's shape.
func (a *App) secretCredentialSpec(ctx context.Context, svc mcpService, methodID string) ext.OpsCredentialSpec {
	if svc.AddonInstallID != "" {
		if install, err := a.addons.getInstall(ctx, svc.AddonInstallID); err == nil {
			if manifest, err := install.manifest(); err == nil {
				if method, ok := manifest.SecretMethod(methodID); ok && method.CredentialType != "" {
					spec := ext.OpsCredentialSpec{Type: method.CredentialType, Fields: make(map[string]string, len(method.Fields))}
					for _, field := range method.Fields {
						spec.Fields[field.Key] = field.VaultField
					}
					return spec
				}
			}
		}
	}
	if entry, ok := a.opsCatalogEntryFor(ctx, svc); ok {
		return opsCredentialSpec(entry)
	}
	return ext.OpsCredentialSpec{}
}

func (a *App) opsApprovers(ctx context.Context, svc mcpService, member string) ([]string, error) {
	if svc.Scope == "user" || svc.Scope == "" {
		return []string{member}, nil
	}
	variant := a.opsEdition()
	if variant == nil {
		return nil, mcpFailure("ops_not_approver", "")
	}
	approvers, err := variant.Approvers(ctx, svc.ID, member)
	if err != nil {
		return nil, err
	}
	if len(approvers) == 0 || slices.Contains(approvers, "") {
		return nil, mcpFailure("ops_not_approver", "")
	}
	slices.Sort(approvers)
	return slices.Compact(approvers), nil
}

type opsCredentialExecution struct {
	credential mcpCredential
	binding    mcpBinding
}

type opsStoredPreview struct {
	wire.OpsPreview

	ServerQuote  *ext.OpsServerQuote `json:"serverQuote,omitempty"`
	QuoteRef     string              `json:"quoteRef,omitempty"`
	VendorFields json.RawMessage     `json:"vendorFields,omitempty"`
	PriorUnknown bool                `json:"priorUnknown,omitempty"`
	// Set on flow calls only: the quoted worst case of a cost call, and the
	// plugin (version:manifest digest) the preview was made with.
	FlowWorst  int64  `json:"flowWorst,omitempty"`
	FlowDigest string `json:"flowDigest,omitempty"`
}

func (a *App) buildOpsPreview(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, reason string, active *opsCredentialExecution) (opsStoredPreview, error) {
	if isAddonOperation(tool.Name) {
		return addonOpsPreview(call, svc, args, reason), nil
	}
	if svc.AddonInstallID != "" && tool.Name != opsPolicyTool {
		return a.buildAddonOpsPreview(ctx, call, svc, tool, args, reason, active)
	}
	if tool.Name == opsPolicyTool {
		return opsPolicyPreview(svc, args, reason)
	}
	label := tool.Title
	if label == "" {
		label = tool.Name
	}
	preview := opsStoredPreview{OpsPreview: wire.OpsPreview{Summary: wire.LocalText{ZH: label, EN: label}, Lines: []wire.LocalText{}, Reason: reason}}
	preview.PreviewHash = ext.OpsPreviewHash(tool.Name, args, nil)
	return preview, nil
}

func (a *App) openOpsCall(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, reason, key string) (opsCall, []string, error) {
	return a.openOpsCallKey(ctx, call, svc, tool, args, reason, key, false)
}

func (a *App) openOpsCallKey(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, reason, key string, rawKey bool) (opsCall, []string, error) {
	svc = a.withServiceLabel(ctx, svc)
	if svc.AddonInstallID != "" && call.AddonVersion == "" {
		install, err := a.addons.getInstall(ctx, svc.AddonInstallID)
		if err != nil {
			return call, nil, err
		}
		call.AddonVersion = install.Version
	}
	store := a.opsCalls()
	if key == "" {
		call.IdemKey = call.ID
	} else if rawKey {
		call.IdemKey = key
	} else {
		call.IdemKey = opsDigest([]byte(key))
	}
	appDedup := call.AppInstallID != "" && key != "" && rawKey
	if key != "" {
		var previous opsCall
		var err error
		if appDedup {
			previous, err = store.appCallByKey(ctx, call)
		} else {
			previous, err = store.exactCall(ctx, call)
		}
		if err == nil {
			if appDedup && !opsAppCallMatches(previous, call) {
				return call, nil, mcpFailure("idempotency_conflict", "")
			}
			ids, err := store.listDecisions(ctx, previous.ID)
			return previous, ids, err
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return call, nil, err
		}
	}
	priorUnknown, err := store.priorUnknown(ctx, call)
	if err != nil {
		return call, nil, err
	}
	preview, err := a.buildOpsPreview(ctx, call, svc, tool, args, reason, nil)
	if err != nil {
		return call, nil, err
	}
	call.PreviewHash = preview.PreviewHash
	preview.PriorUnknown = priorUnknown
	call.savePreview(preview)
	call.ArgsCT, err = a.sealMCP("ops-call-args|"+call.ID, string(args))
	if err != nil {
		return call, nil, err
	}
	call.Status, call.ExpiresAt = "awaiting_confirmation", call.CreatedAt+opsApprovalTTL.Milliseconds()
	var approvers []string
	if call.Tool == addonInstallOp {
		approvers, err = a.addonInstallApprovers(ctx, svc.Scope, svc.ScopeID, call.Member)
	} else if call.Tool == addonDisconnectOp {
		approvers = []string{call.Member}
	} else {
		approvers, err = a.opsApprovers(ctx, svc, call.Member)
	}
	if err != nil {
		return call, nil, err
	}
	call.ApproverKind = "admin"
	if len(approvers) == 1 && approvers[0] == call.Member {
		call.ApproverKind = "self"
	}
	var cards []AgentDecision
	var reused bool
	call, cards, reused, err = a.commitOpenOpsCall(ctx, call, svc, preview, approvers, appDedup, key)
	if err != nil {
		return call, nil, err
	}
	if reused {
		ids, err := store.listDecisions(ctx, call.ID)
		return call, ids, err
	}
	ids := make([]string, 0, len(cards))
	for _, card := range cards {
		ids = append(ids, card.ID)
		a.announceDecision(card)
	}
	return call, ids, nil
}

func (a *App) commitOpenOpsCall(ctx context.Context, call opsCall, svc mcpService, preview opsStoredPreview, approvers []string, appDedup bool, key string) (opsCall, []AgentDecision, bool, error) {
	var cards []AgentDecision
	var reused bool
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var id string
		if call.SessionID != "" {
			if runID, bot := opsBotRunID(call.SessionID); bot {
				if err := tx.QueryRowContext(ctx, "SELECT run_id FROM kite_bot_runs WHERE owner=? AND run_id=? AND state='running' FOR UPDATE",
					call.Member, runID).Scan(&id); err != nil {
					return mcpFailure("bot_not_found", "")
				}
			} else if err := lockOpsSessionTx(ctx, tx, call.SessionID); err != nil {
				return err
			}
		}
		if call.Tool != addonInstallOp {
			if err := tx.QueryRowContext(ctx, "SELECT id FROM mcp_services WHERE id=? FOR UPDATE", call.ServiceID).Scan(&id); err != nil {
				return err
			}
		}
		if appDedup {
			if err := lockAddonInstallForUpdate(ctx, tx, call.AppInstallID); err != nil {
				if errors.Is(err, sql.ErrNoRows) {
					return mcpFailure("app_unavailable", "")
				}
				return err
			}
		}
		var previous opsCall
		var matchErr error
		if appDedup {
			previous, matchErr = appCallByKeyTx(ctx, tx, call)
			if matchErr == nil && !opsAppCallMatches(previous, call) {
				return mcpFailure("idempotency_conflict", "")
			}
		} else {
			previous, matchErr = opsEquivalentCall(ctx, tx, call)
		}
		if matchErr == nil {
			call, reused = previous, true
			return nil
		}
		if !errors.Is(matchErr, sql.ErrNoRows) {
			return matchErr
		}
		if err := opsPendingLimitTx(ctx, tx, call); err != nil {
			return err
		}
		if err := insertOpsCall(ctx, tx, call); err != nil {
			return err
		}
		if call.Via == "web" && call.ApproverKind == "self" {
			return nil
		}
		var err error
		cards, err = a.insertOpsCardsTx(ctx, tx, call, svc, preview, approvers)
		return err
	})
	if err != nil && (call.Tool == addonInstallOp || key != "") && mcpDuplicate(err) {
		err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
			var previous opsCall
			var readErr error
			if appDedup {
				previous, readErr = appCallByKeyTx(ctx, tx, call)
				if readErr == nil && !opsAppCallMatches(previous, call) {
					return mcpFailure("idempotency_conflict", "")
				}
			} else {
				previous, readErr = opsEquivalentCall(ctx, tx, call)
			}
			if readErr == nil {
				call, reused = previous, true
			}
			return readErr
		})
	}
	return call, cards, reused, err
}

// insertOpsCardsTx asks each approver about a call, in the transaction that set
// it waiting.
func (a *App) insertOpsCardsTx(ctx context.Context, tx *sql.Tx, call opsCall, svc mcpService, preview opsStoredPreview, approvers []string) ([]AgentDecision, error) {
	var cards []AgentDecision
	expires := time.UnixMilli(call.ExpiresAt).UTC()
	for _, approver := range approvers {
		body, err := json.Marshal(a.opsCallView(call, svc, approver))
		if err != nil {
			return nil, err
		}
		question := preview.Summary.ZH
		if preview.Summary.EN != "" && a.accountAgentLocale(approver) == agenttext.EN {
			question = preview.Summary.EN
		}
		options := []string{"confirm", "reject"}
		card := AgentDecision{ID: opsDecisionPrefix + uuid.NewString(), Owner: approver,
			Question: question, SessionID: call.SessionID, TaskID: call.ActionID,
			AskerCredential: call.AskerCredential, AskerName: call.AskerName,
			Options: options, Context: string(body), Persistent: true, Status: decisionPending,
			CreatedAt: time.UnixMilli(call.CreatedAt).UTC(), ExpiresAt: &expires}
		if err := insertOpsDecision(ctx, tx, card, call.ID); err != nil {
			return nil, err
		}
		cards = append(cards, card)
	}
	return cards, nil
}

func (a *App) claimRunningOpsCall(ctx context.Context, call opsCall) (opsCall, bool, error) {
	if call.AppInstallID == "" {
		if err := insertOpsCall(ctx, a.opsCalls().db, call); err != nil {
			return call, false, err
		}
		return call, false, nil
	}
	tx, err := a.opsCalls().db.BeginTx(ctx, nil)
	if err != nil {
		return call, false, err
	}
	defer func() { _ = tx.Rollback() }()
	if err := lockAddonInstallForUpdate(ctx, tx, call.AppInstallID); err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return call, false, mcpFailure("app_unavailable", "")
		}
		return call, false, err
	}
	existing, err := appCallByKeyTx(ctx, tx, call)
	if err == nil {
		if !opsAppCallMatches(existing, call) {
			return call, false, mcpFailure("idempotency_conflict", "")
		}
		return existing, true, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return call, false, err
	}
	if err := insertOpsCall(ctx, tx, call); err != nil {
		return call, false, err
	}
	if err := tx.Commit(); err != nil {
		return call, false, err
	}
	return call, false, nil
}

func opsConfirmationForCall(call opsCall, decisions []string) wire.OpsNeedsConfirmation {
	var preview *wire.OpsPreview
	var stored opsStoredPreview
	if len(call.Preview) > 0 && json.Unmarshal(call.Preview, &stored) == nil {
		preview = &stored.OpsPreview
	}
	return wire.OpsNeedsConfirmation{
		Status: "needs_confirmation", CallID: call.ID, DecisionIDs: decisions, Preview: preview,
	}
}

func opsPendingLimitTx(ctx context.Context, tx *sql.Tx, call opsCall) error {
	var count int
	if call.AppInstallID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_calls WHERE app_install_id=? AND status='awaiting_confirmation' AND expires_at_ms>?`,
			call.AppInstallID, call.CreatedAt).Scan(&count); err != nil {
			return err
		}
	} else if call.SessionID != "" {
		if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_calls WHERE session_id=? AND status='awaiting_confirmation' AND expires_at_ms>?`,
			call.SessionID, call.CreatedAt).Scan(&count); err != nil {
			return err
		}
	} else {
		return nil
	}
	if count >= 5 {
		return mcpFailure("ops_pending_limit", "")
	}
	return nil
}

func insertOpsDecision(ctx context.Context, tx *sql.Tx, d AgentDecision, callID string) error {
	if err := insertOpsDecisionCardTx(ctx, tx, d); err != nil {
		return err
	}
	_, err := tx.ExecContext(ctx, "INSERT INTO ops_call_decisions (call_id,decision_id,approver) VALUES (?,?,?)", callID, d.ID, d.Owner)
	return err
}

func (a *App) opsCallView(call opsCall, svc mcpService, viewer string) wire.OpsCallView {
	stamp := func(ms int64) string {
		if ms == 0 {
			return ""
		}
		return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
	}
	locale := a.accountAgentLocale(viewer)
	view := wire.OpsCallView{
		CallID: call.ID, ServiceID: call.ServiceID, ServiceName: a.withServiceLabel(a.backgroundParent(), svc).nameFor(locale), Tool: call.Tool,
		ToolLabel: a.opsToolLabel(svc, call.Tool, locale), CatalogID: svc.CatalogID,
		Risk: call.Risk, Status: call.Status, Code: call.Code, Kind: "call", SettledBy: call.DecidedBy,
		Who:       wire.OpsActor{Kind: "me", SessionID: call.SessionID, ActionID: call.ActionID},
		CreatedAt: stamp(call.CreatedAt), DecidedAt: stamp(call.DecidedAt), FinishedAt: stamp(call.FinishedAt), ExpiresAt: stamp(call.ExpiresAt),
	}
	if call.SessionID != "" || call.AskerCredential != "" || call.Via == "external" {
		view.Who.Kind, view.Who.Name = "agent", a.opsAgentName(locale, call.SessionID, call.AskerName)
	}
	if task, ok := a.taskOf(call.ActionID); ok && task.Owner == call.Owner && task.DeletedAt == nil && task.hasCodename() {
		view.Who.ActionName = task.Codename
	}
	if svc.Scope != "" && svc.Scope != "user" {
		// 网页按成员筛选靠这个字段对回账号，团队成员这一类仍给账号号。
		view.Who.Kind, view.Who.Name = "member", call.Member
	}
	if call.AppInstallID != "" {
		view.Who = wire.OpsActor{Kind: "app", AppName: a.appDisplayName(a.backgroundParent(), call.AppInstallID, locale)}
	}
	if runID, bot := opsBotRunID(call.SessionID); bot && a.bots != nil {
		view.Who = wire.OpsActor{Kind: "automation"} // 自动化已删：不带名字与运行号，网页写「已删除的自动化」
		ctx, cancel := context.WithTimeout(context.Background(), time.Second)
		defer cancel()
		if run, err := a.bots.getRun(ctx, call.Member, runID); err == nil {
			if bot, err := a.bots.get(ctx, call.Member, run.BotID); err == nil {
				view.Who.Name, view.Who.BotID, view.Who.RunID = bot.Name, bot.BotID, run.RunID
				view.Who.RunAt = run.CreatedAt.Format(time.RFC3339Nano)
			}
		}
	}
	if len(call.Preview) > 0 {
		_ = json.Unmarshal(call.Preview, &view.Preview)
		var stored opsStoredPreview
		if json.Unmarshal(call.Preview, &stored) == nil {
			view.PriorUnknown = stored.PriorUnknown
			if view.Preview != nil && view.Preview.PreviewHash == "" {
				view.Preview = nil
			}
		}
	}
	return view
}

// opsToolLabel 是操作记录里给人看的动作名：取服务目录里这项工具的显示名，目录里查不到就用通用说法，不回落到工具原名。
func (a *App) opsToolLabel(svc mcpService, tool string, locale agenttext.Locale) string {
	if tool == opsPolicyTool {
		return agenttext.T(locale, "ops.policy.label", nil)
	}
	if entry, ok := a.opsCatalogEntryFor(a.backgroundParent(), svc); ok {
		if i := slices.IndexFunc(entry.Tools, func(item ext.OpsCatalogTool) bool { return item.Name == tool }); i >= 0 {
			item := entry.Tools[i]
			label := item.Label.ZH
			if locale == agenttext.EN && item.Label.EN != "" || label == "" {
				label = item.Label.EN
			}
			if label != "" {
				return label
			}
		}
	}
	return agenttext.T(locale, "ops.tool.generic", nil)
}

func opsConfirmationResult(call opsCall, decisions []string, en bool) (json.RawMessage, error) {
	locale := agenttext.ZH
	if en {
		locale = agenttext.EN
	}
	var preview opsStoredPreview
	_ = json.Unmarshal(call.Preview, &preview)
	message := agenttext.T(locale, "ops.confirm.sent", nil)
	if preview.PriorUnknown {
		message = agenttext.T(locale, "ops.confirm.sent_prior_unknown", nil)
	}
	return json.Marshal(map[string]any{
		"content":           []map[string]string{{"type": "text", "text": message + " (callId=" + call.ID + ")"}},
		"structuredContent": opsConfirmationForCall(call, decisions),
	})
}

func (a *App) logOpsCallToAction(ctx context.Context, call opsCall) {
	if call.ActionID == "" || call.Risk == "read" {
		return
	}
	body, _ := json.Marshal(map[string]string{
		"callId": call.ID, "member": call.Member, "serviceId": call.ServiceID,
		"tool": call.Tool, "risk": call.Risk, "status": call.Status, "code": call.Code,
	})
	_, _ = a.appendActionLog(ctx, call.Owner, dossierActor{Kind: dossierActorUser}, call.ActionID, "ops_call", string(body), nil, call.ID)
}

func (a *App) recordDeniedOpsCall(ctx context.Context, call opsCall, code string) {
	if call.Member == "" {
		return
	}
	call.Status, call.Code, call.FinishedAt = "denied", code, mcpNow()
	call.ArgsCT = nil
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if err := insertOpsCall(ctx, a.opsCalls().db, call); err == nil {
		a.logOpsCallToAction(ctx, call)
	}
}

func opsFailureCode(err error) string {
	var addonErr addonProblem
	var needsYou ext.OpsNeedsYou
	switch {
	case err == nil:
		return ""
	case errors.As(err, &addonErr):
		return addonErr.Code
	case errors.As(err, &needsYou):
		return "ops_needs_you"
	case errors.Is(err, ext.ErrOpsCredentialUnusable):
		return "ops_credential_unusable"
	case errors.Is(err, ext.ErrMCPCredentialGone):
		return "mcp_credential_gone"
	case mcpUpstreamStatus(err, http.StatusForbidden), mcpUpstreamStatus(err, http.StatusUnauthorized):
		return "ops_permission_denied"
	default:
		switch err.Error() {
		case "mcp_vault_unreachable", "ops_needs_presence", "server_quote_expired", "ops_preview_stale", "server_release_blocked", "server_billing_unknown",
			"mcp_binding_required", "ops_call_settled", "invalid_arguments", "feature_unavailable":
			return err.Error()
		}
		return mcpNetworkCode(err)
	}
}

func opsInputField(err error) string {
	var addonErr addonProblem
	if errors.As(err, &addonErr) {
		return addonErr.Field
	}
	var problem mcpError
	if errors.As(err, &problem) {
		return problem.field
	}
	return ""
}

func opsIsTerminal(status string) bool {
	switch status {
	case "denied", "succeeded", "failed", "unknown", "rejected", "expired", "stale":
		return true
	}
	return false
}

type opsHookError string

func (err opsHookError) Error() string { return string(err) }

// errOpsUnsettled：云厂商已经返回成功、登记没做完。记结果未知，留给定时核对补登记。
var errOpsUnsettled = errors.New("ops_outcome_unknown")

func opsResultStatus(risk string, result json.RawMessage, err error) (string, string) {
	if err != nil {
		if errors.Is(err, errOpsUnsettled) {
			return "unknown", errOpsUnsettled.Error()
		}
		var hook opsHookError
		if errors.As(err, &hook) {
			return "failed", hook.Error()
		}
		var upstream *mcpUpstreamError
		code := opsFailureCode(err)
		if code == "ops_outcome_unknown" || code == "connect_outcome_unknown" {
			return "unknown", code
		}
		if risk != "read" && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			errors.As(err, &upstream) && upstream.status >= 500 || code == "mcp_machine_interrupted" ||
			code == "mcp_upstream_unreachable" || code == "mcp_upstream_timeout") {
			return "unknown", "ops_outcome_unknown"
		}
		return "failed", code
	}
	if opsRefused(result) {
		return "failed", "ops_upstream_rejected"
	}
	return "succeeded", ""
}

// opsRefused 只读结果最外层的 isError：插件自己写的错误详情格式不对，也照样认出拒绝。
func opsRefused(result json.RawMessage) bool {
	var body struct {
		IsError bool `json:"isError"`
	}
	return json.Unmarshal(result, &body) == nil && body.IsError
}

func isOpsDecision(id string) bool { return strings.HasPrefix(id, opsDecisionPrefix) }

func (a *App) authorizeOpsTool(ctx context.Context, member, serviceID, name string, internal bool) (mcpService, mcpCatalogTool, error) {
	var service mcpService
	var tool mcpCatalogTool
	e, err := a.resolveMCP(ctx, member)
	if err != nil {
		return service, tool, err
	}
	for _, candidate := range e.services {
		if candidate.ID == serviceID {
			service = candidate
			break
		}
	}
	if service.ID == "" {
		return service, tool, mcpFailure("mcp_service_not_found", "")
	}
	if service.AddonInstallID == "" {
		if _, pinned := a.opsPin(service.CatalogID); pinned {
			return service, tool, addonProblem{Code: "plugin_unavailable", ServiceID: service.ID}
		}
	}
	tools, err := e.tools(ctx, service.ID)
	if err != nil {
		return service, tool, err
	}
	for _, candidate := range tools {
		if candidate.Name == name || candidate.ExposedName == name {
			tool = a.opsCurrentToolRisk(service, candidate)
			break
		}
	}
	if tool.Name == "" || tool.Access == "blocked" || a.opsToolInternal(service, tool.Name) && !internal {
		return service, tool, mcpFailure("mcp_tool_unknown", "")
	}
	if tool.Access == "grant" && (!slices.Contains(e.scope.Grants[service.ID], tool.Name) || slices.Contains(e.scope.Revoked[service.ID], tool.Name)) {
		return service, tool, mcpFailure("mcp_tool_grant_required", "")
	}
	access, _, err := e.serviceAccess(ctx, service)
	if err != nil {
		return service, tool, err
	}
	switch access {
	case "available", "authorized":
	case "disabled":
		// A plugin waiting for its account has its service off: name what is
		// missing, as the agent entry does.
		if install, err := a.addons.getInstall(ctx, service.AddonInstallID); err == nil && install.awaitsAccount() {
			return service, tool, mcpFailure("mcp_binding_required", "")
		}
		return service, tool, mcpFailure("mcp_service_disabled", "")
	case "revoked", "shadowed":
		return service, tool, mcpFailure("mcp_access_revoked", "")
	case "expired":
		return service, tool, mcpFailure("mcp_binding_expired", "")
	default:
		return service, tool, mcpFailure("mcp_binding_required", "")
	}
	return service, tool, a.checkMCPEgress(ctx, service, false)
}

// executeOpsTool is runOpsTool with the result cut to what a record keeps.
func (a *App) executeOpsTool(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, en bool) (json.RawMessage, error) {
	result, err := a.runOpsTool(ctx, call, svc, tool, args, en)
	return boundOpsResult(result, en, opsResultMaxBytes), err
}

// runOpsTool returns the whole result. With an error there is one only when it
// explains the error.
func (a *App) runOpsTool(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, en bool) (json.RawMessage, error) {
	ctx = a.opsCredentialContext(ctx, svc, call.ID)
	ctx, cancel := context.WithTimeout(withMCPEgressActor(ctx, call.Member, "call"), 60*time.Second)
	defer cancel()
	credential, binding, err := a.credentialFor(ctx, svc, call.Member, 0)
	if err != nil {
		return nil, flowUnsent(call, err)
	}
	defer credential.Ops.Close()
	result, err := a.executeOpsWithCredential(ctx, call, svc, tool, args, en, credential, binding)
	if err != nil {
		var problem addonProblem
		// A flow call keeps every answer: a failed one may still name what it made.
		if call.Via == "flow" || errors.As(err, &problem) && (problem.Next != "" || problem.Relay) {
			return result, err // the explanation belongs in the record of the call
		}
		return nil, err
	}
	return result, nil
}

func (a *App) executeOpsWithCredential(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, en bool, credential mcpCredential, binding mcpBinding) (json.RawMessage, error) {
	if svc.AddonInstallID != "" {
		var preview opsStoredPreview
		_ = json.Unmarshal(call.Preview, &preview)
		result, err := a.executeAddonTool(ctx, call, svc, tool, args, en, credential, binding, preview.addonFrozenPreview())
		if call.Via == "flow" {
			return result, err // the permission guide would replace what the plugin returned
		}
		return a.explainMissingPermission(ctx, svc, binding, en, result, err)
	}
	if call.Risk != "read" {
		ctx = context.WithValue(ctx, mcpPreventToolReplay{}, true)
	}
	result, cut, err := a.mcp.upstream.callTool(ctx, svc, call.Member, binding.version(), credential, tool.Name, args)
	if call.Risk == "read" && mcpUpstreamStatus(err, http.StatusUnauthorized) && svc.AuthKind == "oauth" {
		credential, binding, err = a.credentialFor(ctx, svc, call.Member, binding.UpdatedAt)
		if err != nil {
			return nil, err
		}
		defer credential.Ops.Close()
		result, cut, err = a.mcp.upstream.callTool(ctx, svc, call.Member, binding.version(), credential, tool.Name, args)
	}
	if mcpUpstreamStatus(err, http.StatusUnauthorized) && binding.State == "authorized" && (svc.AuthKind != "oauth" || call.Risk == "read") {
		// Same as a plain service call: the upstream no longer accepts the
		// binding (after the one refresh read calls get), so it turns expired
		// and the member is asked to bind again.
		return nil, a.markExpired(ctx, binding)
	}
	if err != nil {
		return nil, err
	}
	return frameResult(result, svc.DisplayName, en, cut, credential)
}

func (a *App) recordOpsOutcome(ctx context.Context, call *opsCall, result json.RawMessage, executionErr error, from string) error {
	call.Status, call.Code = opsResultStatus(call.Risk, result, executionErr)
	call.FinishedAt = mcpNow()
	call.Result = result
	override, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	call.retainArgs = a.opsRetainsArgs(override, *call, call.Status)
	if err := a.opsCalls().receipt(override, *call, from); err != nil {
		return err
	}
	a.logOpsCallToAction(override, *call)
	return nil
}

// opsRetainsArgs reports whether a call keeps its sealed arguments so that
// reconciliation can read them.
func (a *App) opsRetainsArgs(ctx context.Context, call opsCall, status string) bool {
	if call.AddonVersion == "" || len(call.ArgsCT) == 0 || status != "succeeded" && status != "unknown" {
		return false
	}
	service, err := a.mcp.store.getService(ctx, call.ServiceID)
	if err != nil || service.AddonInstallID == "" {
		return false
	}
	install, definition, err := a.addonOpsDefinition(ctx, service, call.Tool)
	return err == nil && install.Version == call.AddonVersion && definition.Reconcilable
}

func (a *App) answerOpsCall(ctx context.Context, callID, actor, previewHash string, reject bool) (opsCall, error) {
	var call opsCall
	if !a.opsEnabled() {
		return call, mcpFailure("mcp_feature_off", "")
	}
	if isOpsDecision(callID) {
		if !reject {
			return call, mcpFailure("mcp_input_invalid", "")
		}
		return a.rejectOpsConnectCard(ctx, callID, actor)
	}
	store := a.opsCalls()
	call, err := store.get(ctx, callID)
	if errors.Is(err, sql.ErrNoRows) {
		return opsCall{}, mcpFailure("mcp_tool_unknown", "")
	}
	if err != nil {
		return opsCall{}, err
	}
	// 鉴权没做完就出错时，回包里不带这次调用的任何内容。
	cardOwner, err := store.approver(ctx, callID, actor)
	if err != nil {
		return opsCall{}, err
	}
	if !cardOwner && (call.ApproverKind != "self" || call.Owner != actor) {
		return opsCall{}, mcpFailure("ops_not_approver", "")
	}
	if call.Status != "awaiting_confirmation" {
		return call, mcpFailure("ops_call_settled", "")
	}
	if call.ExpiresAt <= mcpNow() {
		return call, mcpFailure("ops_call_expired", "")
	}
	var svc mcpService
	var tool mcpCatalogTool
	if call.Tool == addonInstallOp {
		svc = mcpService{ID: call.ServiceID, Scope: call.Scope, ScopeID: call.ScopeID}
	} else if call.Tool == addonDisconnectOp {
		svc, err = a.mcpVisibleService(ctx, actor, call.ServiceID)
	} else if isAddonOperation(call.Tool) {
		svc, err = a.mcpAdminService(ctx, actor, call.ServiceID)
	} else if call.Tool == opsPolicyTool {
		svc, err = a.opsPolicyService(ctx, actor, call.ServiceID)
	} else {
		svc, tool, err = a.authorizeOpsTool(ctx, call.Member, call.ServiceID, call.Tool, true)
	}
	if err != nil {
		return opsCall{}, err
	}
	var approvers []string
	if call.Tool == addonInstallOp {
		approvers, err = a.addonInstallApprovers(ctx, svc.Scope, svc.ScopeID, call.Member)
	} else if call.Tool == addonDisconnectOp {
		approvers = []string{call.Member}
	} else {
		approvers, err = a.opsApprovers(ctx, svc, call.Member)
	}
	if err != nil {
		return opsCall{}, err
	}
	if !slices.Contains(approvers, actor) {
		return opsCall{}, mcpFailure("ops_not_approver", "")
	}
	if call.Via == "flow" {
		return a.answerFlowCall(ctx, call, actor, previewHash, reject)
	}
	if call.Tool == opsPolicyTool && !reject {
		return a.applyPolicyCall(ctx, call, svc, actor, previewHash)
	}
	// 同意要动用凭据时，先取到凭据再认领。只差用户在保管应用里处理一下、或稍后再取就好的，这次同意
	// 不作废：不认领、不答复卡、什么都不记，处理好后用同一份同意再提交。
	var held opsCredentialExecution
	var heldErr error
	opCtx := ctx
	if !reject && !isAddonOperation(call.Tool) {
		var cancel context.CancelFunc
		opCtx, cancel = context.WithTimeout(a.opsCredentialContext(ctx, svc, call.ID), 60*time.Second)
		defer cancel()
		held.credential, held.binding, heldErr = a.credentialFor(opCtx, svc, call.Member, 0)
		if opsCredentialRecoverable(heldErr) {
			return call, heldErr
		}
		if heldErr == nil {
			defer held.credential.Ops.Close()
		}
	}
	status, answer := "confirmed", "confirm"
	if reject {
		status, answer = "rejected", "reject"
	}
	now := mcpNow()
	claimed, err := a.claimOpsCall(ctx, call, actor, answer, status, now)
	if err != nil {
		return call, err
	}
	if !claimed {
		call, err = store.get(ctx, call.ID)
		if err != nil {
			return call, err
		}
		if call.Status == "awaiting_confirmation" && call.ExpiresAt <= mcpNow() {
			return call, mcpFailure("ops_call_expired", "")
		}
		return call, mcpFailure("ops_call_settled", "")
	}
	call.Status, call.DecidedBy, call.DecidedAt = status, actor, now
	// 答复这一刻就让其它打开着的页面收起这张卡：执行可能要很久，不等它跑完。
	a.eachOpsCard(ctx, call.ID, a.broadcastDecision)
	defer a.emitOpsSettlement(context.WithoutCancel(ctx), call.ID)
	if reject {
		call.FinishedAt = now
		a.logOpsCallToAction(ctx, call)
		return call, nil
	}
	plain, ok, legacy := a.openMCP(call.ArgsCT, "ops-call-args|"+call.ID)
	if !ok || legacy {
		call.Status, call.Code, call.FinishedAt = "failed", "mcp_vault_unreachable", mcpNow()
		return call, store.receipt(ctx, call, "confirmed")
	}
	args := json.RawMessage(plain)
	defer clear(args)
	if isAddonOperation(call.Tool) {
		opCtx, cancel := context.WithTimeout(ctx, 60*time.Second)
		defer cancel()
		return a.confirmAddonCall(opCtx, call, svc, actor, previewHash, args)
	}
	if heldErr != nil {
		err := a.recordOpsOutcome(ctx, &call, nil, heldErr, "confirmed")
		return call, err
	}
	return a.executeConfirmedOpsCall(opCtx, store, call, svc, tool, args, previewHash, held)
}

func (a *App) executeConfirmedOpsCall(ctx context.Context, store opsCallStore, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, previewHash string, held opsCredentialExecution) (opsCall, error) {
	var oldPreview opsStoredPreview
	_ = json.Unmarshal(call.Preview, &oldPreview)
	preview, err := a.buildOpsPreview(ctx, call, svc, tool, args, oldPreview.Reason, &held)
	if err != nil && opsFailureCode(err) != "ops_preview_stale" {
		call.Status, call.Code, call.FinishedAt = "failed", opsFailureCode(err), mcpNow()
		var problem addonProblem
		if errors.As(err, &problem) && problem.Next != "" {
			call.Result = permissionNotice(problem)
		}
		return call, store.receipt(ctx, call, "confirmed")
	}
	if err != nil || previewHash != call.PreviewHash || preview.PreviewHash != call.PreviewHash || call.Risk != opsRisk(tool) {
		call.Status, call.Code, call.FinishedAt = "stale", "ops_preview_stale", mcpNow()
		if err := store.receipt(ctx, call, "confirmed"); err != nil {
			return call, err
		}
		a.logOpsCallToAction(ctx, call)
		return call, mcpFailure("ops_preview_stale", "")
	}
	if svc.AddonInstallID != "" {
		preview.PriorUnknown = oldPreview.PriorUnknown
		preview.Reason = oldPreview.Reason
		call.Preview, _ = json.Marshal(preview)
	}
	changed, err := store.db.ExecContext(ctx, "UPDATE ops_calls SET status='running',preview_json=? WHERE id=? AND status='confirmed'", []byte(call.Preview), call.ID)
	if err := mcpRequireWrite(changed, err); err != nil {
		return call, err
	}
	call.Status = "running"
	result, executionErr := a.executeClaimedOps(ctx, call, svc, tool, args, held.credential, held.binding)
	result = boundOpsResult(result, a.accountAgentLocale(call.Member) == agenttext.EN, opsResultMaxBytes)
	err = a.recordOpsOutcome(ctx, &call, result, executionErr, "running")
	return call, err
}

// opsCredentialRecoverable：凭据这会儿取不到，但用户在保管应用里处理一下、或稍后再取就能好。
// 凭据已删除、已不可用不在其中。
func opsCredentialRecoverable(err error) bool {
	switch opsFailureCode(err) {
	case "ops_needs_you", "ops_needs_presence", "mcp_vault_unreachable":
		return true
	}
	return false
}

// claimOpsCall 认领一次仍在等待确认的调用并答复它的卡，两件事同一个事务：同一次调用最多认领一次。
func (a *App) claimOpsCall(ctx context.Context, call opsCall, actor, answer, status string, now int64) (bool, error) {
	var claimed bool
	err := a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		claimed, err = a.opsCalls().claim(ctx, tx, call, actor, now, status)
		if err != nil || !claimed {
			return err
		}
		ids, err := opsDecisionIDs(ctx, tx, call.ID)
		if err != nil {
			return err
		}
		return answerOpsDecisionCardsTx(ctx, tx, ids, actor, answer, time.UnixMilli(now).UTC())
	})
	return claimed, err
}

func (a *App) executeClaimedOps(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, credential mcpCredential, binding mcpBinding) (json.RawMessage, error) {
	role := ""
	if install, definition, err := a.addonOpsDefinition(ctx, svc, tool.Name); err == nil && install.Source == "official" {
		role = definition.Role
	}
	if !isOpsServerMutationRole(role) || !a.opsToolInternal(svc, tool.Name) {
		return a.executeOpsWithCredential(ctx, call, svc, tool, args, false, credential, binding)
	}
	hooks := installedProvider[ext.OpsInternalHooks](a.plugins, nil)
	if hooks == nil {
		return nil, mcpFailure("mcp_tool_unknown", "")
	}
	var approved opsStoredPreview
	_ = json.Unmarshal(call.Preview, &approved)
	if approved.ServerQuote != nil && role == "create_server" {
		args, _ = json.Marshal(map[string]string{"quoteId": approved.QuoteRef})
	}
	input := ext.OpsInternalCall{Owner: call.Owner, Member: call.Member, ServiceID: svc.ID, Tool: role,
		Args: args, Via: call.Via, SessionID: call.SessionID, ActionID: call.ActionID, Agent: false,
		ServerQuote: approved.ServerQuote}
	prepared, err := hooks.PrepareOpsInternal(ctx, call.ID, input)
	if err != nil {
		return nil, flowUnsent(call, opsHookError(opsFailureCode(err)))
	}
	defer clear(prepared)
	result, err := a.executeOpsWithCredential(ctx, call, svc, tool, prepared, false, credential, binding)
	if err != nil || opsRefused(result) {
		return result, err
	}
	settled, err := hooks.SettleOpsInternal(ctx, call.ID, input, result)
	if err != nil {
		return result, errOpsUnsettled
	}
	return settled, nil
}

// eachOpsCard 逐张取这次调用的卡此刻的样子。
func (a *App) eachOpsCard(ctx context.Context, callID string, each func(owner string, d AgentDecision)) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	rows, err := a.opsCalls().db.QueryContext(ctx, "SELECT decision_id,approver FROM ops_call_decisions WHERE call_id=?", callID)
	type ownerCard struct{ id, owner string }
	cards, err := mcpRows(rows, err, func(row interface{ Scan(...any) error }) (ownerCard, error) {
		var card ownerCard
		err := row.Scan(&card.id, &card.owner)
		return card, err
	})
	if err != nil {
		return
	}
	for _, card := range cards {
		if d, found, err := a.decisions.GetDecision(ctx, card.owner, card.id); err == nil && found {
			each(card.owner, d)
		}
	}
}

func (a *App) emitOpsSettlement(ctx context.Context, callID string, changed ...string) {
	a.eachOpsCard(ctx, callID, func(owner string, d AgentDecision) {
		if len(changed) != 0 && !slices.Contains(changed, d.ID) {
			return
		}
		if d.pending() {
			return // 调用还没有结局时什么都不送
		}
		switch d.Status {
		case decisionWithdrawn, decisionExpired:
			a.broadcastDecision(owner, d)
		}
		a.emitDecisionEvent(owner, d, decisionEventKind(d.Status))
		a.deliverDecisionToAsker(d)
	})
}

type opsInternalHost struct{ app *App }

func (h opsInternalHost) Open(ctx context.Context, in ext.OpsInternalCall) (ext.OpsCallOutcome, error) {
	a := h.app
	if !a.opsEnabled() || in.Owner == "" || in.Owner != in.Member || in.Via != "web" && in.Via != "internal" {
		return ext.OpsCallOutcome{}, mcpFailure("mcp_input_invalid", "")
	}
	args, err := normalizedOpsArgs(in.Args)
	if err != nil {
		return ext.OpsCallOutcome{}, err
	}
	svc, err := a.mcpVisibleService(ctx, in.Member, in.ServiceID)
	if err != nil {
		return ext.OpsCallOutcome{}, err
	}
	entry, ok := a.opsCatalogEntryFor(ctx, svc)
	if !ok {
		return ext.OpsCallOutcome{}, mcpFailure("mcp_tool_unknown", "")
	}
	name := in.Tool
	if canonical := entry.Standard[in.Tool]; canonical != "" {
		name = canonical
	} else if in.Tool == "preview_release_server" && entry.Standard["release_preview"] != "" {
		name = entry.Standard["release_preview"]
	}
	svc, tool, err := a.authorizeOpsTool(ctx, in.Member, in.ServiceID, name, true)
	if err != nil {
		return ext.OpsCallOutcome{}, err
	}
	install, definition, err := a.addonOpsDefinition(ctx, svc, tool.Name)
	if err != nil || install.Source != "official" {
		return ext.OpsCallOutcome{}, mcpFailure("mcp_tool_unknown", "")
	}
	role := definition.Role
	if svc.Scope != "user" || svc.ScopeID != in.Owner ||
		!(a.opsToolInternal(svc, tool.Name) && isOpsServerMutationRole(role) ||
			(role == "quote_server" || role == "release_preview") && opsRisk(tool) == "read") {
		return ext.OpsCallOutcome{}, mcpFailure("mcp_tool_unknown", "")
	}
	if in.PolicyOnly && (!in.Agent || opsRisk(tool) != "read") {
		return ext.OpsCallOutcome{}, mcpFailure("mcp_input_invalid", "")
	}
	call := newOpsCall(in.Member, in.SessionID, in.ActionID, in.Via, args)
	call.setTool(svc, tool, args)
	if in.ServerQuote != nil && role == "create_server" {
		var reference struct{ QuoteID string }
		_ = json.Unmarshal(args, &reference)
		call.savePreview(opsStoredPreview{ServerQuote: in.ServerQuote, QuoteRef: reference.QuoteID})
	}
	switch opsGate(svc, tool, in.Via, false, in.Agent) {
	case opsRun:
		if in.PolicyOnly {
			return ext.OpsCallOutcome{Status: "succeeded"}, nil
		}
	case opsDeny:
		a.recordDeniedOpsCall(ctx, call, "ops_not_allowed")
		return ext.OpsCallOutcome{CallID: call.ID, Status: "denied", Code: "ops_not_allowed"}, mcpFailure("ops_not_allowed", "")
	case opsAsk:
		call, ids, err := a.openOpsCall(ctx, call, svc, tool, args, in.Reason, in.IdempotencyKey)
		out := opsOutcome(call)
		out.DecisionIDs = ids
		return out, err
	}
	call.Status = "running"
	if err := a.retainAddonOpsArguments(ctx, &call, svc, args); err != nil {
		return ext.OpsCallOutcome{}, err
	}
	if err := insertOpsCall(ctx, a.opsCalls().db, call); err != nil {
		return ext.OpsCallOutcome{}, err
	}
	result, executionErr := a.executeOpsTool(ctx, call, svc, tool, args, false)
	err = a.recordOpsOutcome(ctx, &call, result, executionErr, "running")
	return opsOutcome(call), err
}

func (h opsInternalHost) Confirm(ctx context.Context, owner, callID, actor, previewHash string) (ext.OpsCallOutcome, error) {
	return h.answer(ctx, owner, callID, actor, previewHash, false)
}

func (h opsInternalHost) Reject(ctx context.Context, owner, callID, actor string) (ext.OpsCallOutcome, error) {
	return h.answer(ctx, owner, callID, actor, "", true)
}

func (h opsInternalHost) answer(ctx context.Context, owner, callID, actor, previewHash string, reject bool) (ext.OpsCallOutcome, error) {
	if !h.app.opsEnabled() {
		return ext.OpsCallOutcome{}, mcpFailure("mcp_feature_off", "")
	}
	call, err := h.app.opsCalls().get(ctx, callID)
	if err != nil {
		return ext.OpsCallOutcome{}, err
	}
	if call.Owner != owner || call.Via != "web" && call.Via != "internal" {
		return ext.OpsCallOutcome{}, mcpFailure("ops_not_approver", "")
	}
	service, err := h.app.mcpVisibleService(ctx, owner, call.ServiceID)
	if err != nil {
		return ext.OpsCallOutcome{}, err
	}
	install, tool, err := h.app.addonOpsDefinition(ctx, service, call.Tool)
	if err != nil || install.Source != "official" || service.Scope != "user" || service.ScopeID != owner ||
		!isOpsServerMutationRole(tool.Role) || !h.app.opsToolInternal(service, call.Tool) {
		return ext.OpsCallOutcome{}, mcpFailure("ops_not_approver", "")
	}
	call, err = h.app.answerOpsCall(ctx, callID, actor, previewHash, reject)
	return opsOutcome(call), err
}

func isOpsServerMutationRole(role string) bool {
	return role == "create_server" || role == "release_server"
}

func opsOutcome(call opsCall) ext.OpsCallOutcome {
	result := call.Result
	if call.Status == "awaiting_confirmation" {
		result = call.Preview
	}
	return ext.OpsCallOutcome{CallID: call.ID, Status: call.Status, Code: call.Code, Result: result}
}

func (a *App) sweepOpsCalls(ctx context.Context, startup time.Time) {
	if a.mcp == nil || a.mcp.store.db == nil {
		return
	}
	now := time.Now().UTC()
	store := a.opsCalls()
	rows, err := store.db.QueryContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls WHERE
		(status='awaiting_confirmation' AND expires_at_ms<=?) OR
		(? AND status='awaiting_confirmation' AND expires_at_ms>? AND `+opsHasNoPendingCards+`) OR
		(via<>'flow' AND status IN ('confirmed','running') AND COALESCE(decided_at_ms,created_at_ms)<=?) OR
		(via='flow' AND status='running' AND COALESCE(flow_sent_at_ms,created_at_ms)<=?)
		ORDER BY created_at_ms,id LIMIT 100`,
		opsSweeperExpiry(now, a.opsEnabled()), a.opsEnabled(), now.UnixMilli(), max(now.Add(-opsRunTTL).UnixMilli(), startup.UnixMilli()),
		now.Add(-opsRunTTL).UnixMilli())
	calls, err := mcpRows(rows, err, scanOpsCall)
	if err == nil {
		for _, call := range calls {
			previous := call.Status
			// A confirmed flow call was never sent and stays for the executor.
			if call.Via == "flow" && previous == "running" {
				_ = a.settleFlowCall(ctx, call.ID, nil, addonProblem{Code: "ops_outcome_unknown"})
				continue
			}
			if previous == "awaiting_confirmation" && call.ExpiresAt > now.UnixMilli() {
				_, _, _ = a.withdrawOpsDecisionTx(ctx, "", call.ID, "", "", nil)
				continue
			}
			call.Status, call.Code, call.FinishedAt = "unknown", "ops_outcome_unknown", now.UnixMilli()
			if previous == "awaiting_confirmation" {
				call.Status, call.Code = "expired", "ops_call_expired"
			}
			if err := store.receipt(ctx, call, previous); err == nil {
				a.logOpsCallToAction(ctx, call)
				if call.Status == "expired" {
					if ids, err := opsDecisionIDs(ctx, store.db, call.ID); err == nil {
						expireOpsDecisionCards(ctx, store.db, ids, now)
					}
				}
				a.emitOpsSettlement(ctx, call.ID) // 结果无法确认也是结局，一样告诉发起的对话
				a.warnFlowWake(ctx, call)
			}
		}
	}
	if a.opsEnabled() {
		a.reconcileOpsCalls(ctx, now)
	}
	_, _ = store.db.ExecContext(ctx, `UPDATE ops_calls SET args_ct=NULL
		WHERE status IN ('unknown','succeeded') AND args_ct IS NOT NULL AND finished_at_ms<? AND NOT `+flowCostRunOpenSQL, now.Add(-opsReconcileWindow).UnixMilli())
	cutoff := now.Add(-opsRetention).UnixMilli()
	_ = a.mcp.store.deleteOpsCalls(ctx, "SELECT id FROM ops_calls WHERE created_at_ms<? AND tool<>? LIMIT 1000", cutoff, addonDefaultInstallOp)
	a.sweepAddonPreparations(ctx, now)
	if a.addons.db != nil {
		if err := a.addons.sweepIcons(ctx, now); err != nil {
			a.log.Warn("Plugin icons could not be swept", zap.Error(err))
		}
		if err := a.addons.sweepUIViews(ctx, now); err != nil {
			a.log.Warn("Plugin view files could not be swept", zap.Error(err))
		}
	}
	a.sweepAddonRevocations(ctx)
	a.retryRecoverableAddons(ctx, now)
	a.retryOpsAddonBackfill(ctx, now)
	a.retryNotifyAddonBackfill(ctx, now)
	stale, err := a.mcp.store.db.QueryContext(ctx, "SELECT "+mcpServiceColumns+` FROM mcp_services
		WHERE catalog_id IS NOT NULL AND addon_install_id IS NULL AND scope='user' AND created_at_ms<? AND NOT EXISTS
		(SELECT 1 FROM mcp_bindings WHERE service_id=mcp_services.id AND member=mcp_services.scope_id AND state IN ('authorized','expired','revoked'))
		LIMIT 50`, now.Add(-time.Hour).UnixMilli())
	services, err := mcpRows(stale, err, scanMCPService)
	if err == nil {
		for _, svc := range services {
			_ = a.dropPendingOps(ctx, svc)
		}
	}
}

func opsSweeperExpiry(now time.Time, enabled bool) int64 {
	if !enabled {
		return now.Add(opsApprovalTTL).UnixMilli()
	}
	return now.UnixMilli()
}

// opsSweepJob expires unanswered cards, moves silent calls to unknown and
// reconciles them every minute; runOpsSweeper does the startup pass first.
const opsSweepJob = "ops.calls.sweep"

func (a *App) opsSweepReady(context.Context) (bool, error) {
	return a.mcp != nil && a.mcp.store.db != nil, nil
}

func (a *App) runOpsSweeper(ctx context.Context) {
	if a.mcp == nil || a.mcp.store.db == nil {
		return
	}
	a.sweepOpsCalls(ctx, time.Now().UTC())
	a.startSAJobs(ctx, opsSweepJob)
}

const opsReconcileWindow = time.Hour

func (a *App) reconcileOpsCalls(ctx context.Context, now time.Time) {
	store := a.opsCalls()
	// Calls inside the window go first, so that old ones that stay unknown cannot
	// take every round.
	since := now.Add(-opsReconcileWindow).UnixMilli()
	rows, err := store.db.QueryContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE (finished_at_ms>=? OR status='unknown' AND `+flowCostRunOpenSQL+`)
		AND (status='unknown' OR (status='succeeded' AND args_ct IS NOT NULL))
		ORDER BY finished_at_ms<?,finished_at_ms,id LIMIT 50`, since, since)
	unknown, err := mcpRows(rows, err, scanOpsCall)
	if err != nil {
		return
	}
	for _, call := range unknown {
		svc, err := a.mcp.store.getService(ctx, call.ServiceID)
		if err == nil && svc.AddonInstallID != "" {
			a.reconcileAddonCall(ctx, svc, call)
		}
	}
}
