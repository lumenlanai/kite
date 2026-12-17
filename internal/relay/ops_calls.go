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
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/internal/relay/opscatalog"
	"github.com/lumenlanai/kite/internal/relay/opsconn"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/wire"
)

const opsDecisionPrefix = "mx_"

var errOpsDeleteTarget = errors.New("ops_upstream_rejected")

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
	if service.AddonInstallID != "" {
		return a.addonToolInternal(a.backgroundParent(), service, tool)
	}
	if a.mcp == nil {
		return false
	}
	entry, found := a.mcp.catalog.Find(service.CatalogID)
	if !found {
		return false
	}
	definition, _ := entry.Tool(tool)
	return definition.Internal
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
	if entry, found := a.mcp.catalog.Find(svc.CatalogID); found {
		if definition, listed := entry.Tool(tool.Name); listed {
			switch {
			case definition.Risk == "delete":
				tool.Risk, tool.ReadOnly = "delete", false
			case definition.Risk == "write" && definition.ConfirmWrite:
				tool.Risk, tool.ReadOnly, tool.WriteMode = "write", false, "ask"
			}
		}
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
		if via != "web" && (via == "external" || via == "team_member" || !attended || mode == "ask") {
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
	if svc.CatalogID == "aliyun" || svc.CatalogID == "volcengine" {
		call.savePreview(opsStoredPreview{}, args)
	}
}

var opsVendorIdentifier = regexp.MustCompile(`^[a-zA-Z0-9-]{1,64}$`)

func (call *opsCall) savePreview(preview opsStoredPreview, args json.RawMessage) {
	var target struct{ Region, InstanceID string }
	_ = json.Unmarshal(args, &target)
	if !opsVendorIdentifier.MatchString(target.Region) {
		target.Region = ""
	}
	if !opsVendorIdentifier.MatchString(target.InstanceID) {
		target.InstanceID = ""
	}
	if target.Region != "" || target.InstanceID != "" {
		if preview.Reconcile == nil {
			preview.Reconcile = &opsconn.ReconcileTarget{}
		}
		if preview.ServerQuote == nil {
			preview.Reconcile.Region, preview.Reconcile.InstanceID = target.Region, target.InstanceID
		}
	}
	call.Preview, _ = json.Marshal(preview)
}

func (a *App) opsCredentialContext(ctx context.Context, svc mcpService, id string) context.Context {
	use := ext.OpsCredentialUse{CallID: id}
	if svc.AddonInstallID != "" {
		if install, err := a.addons.getInstall(ctx, svc.AddonInstallID); err == nil {
			if manifest, err := install.manifest(); err == nil {
				use.Spec = opscatalog.Entry(manifest.OpsEntry(install.Source, install.RunKind)).CredentialSpec()
			}
		}
	} else if entry, ok := a.mcp.catalog.Find(svc.CatalogID); ok {
		use.Spec = entry.CredentialSpec()
	}
	return ext.WithOpsCredentialUse(ctx, use)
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
	Reconcile    *opsconn.ReconcileTarget `json:"reconcile,omitempty"`
	ServerQuote  *ext.OpsServerQuote      `json:"serverQuote,omitempty"`
	QuoteRef     string                   `json:"quoteRef,omitempty"`
	VendorFields json.RawMessage          `json:"vendorFields,omitempty"`
	PriorUnknown bool                     `json:"priorUnknown,omitempty"`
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
	entry, _ := a.mcp.catalog.Find(svc.CatalogID)
	definition, listed := entry.Tool(tool.Name)
	if listed {
		preview.Summary = definition.Label
	}
	var fields []byte
	if definition.PreviewTool != "" {
		if active == nil {
			ctx = a.opsCredentialContext(ctx, svc, call.ID)
			cred, binding, err := a.credentialFor(ctx, svc, call.Member, 0)
			if err != nil {
				return preview, err
			}
			defer cred.Ops.Close()
			active = &opsCredentialExecution{credential: cred, binding: binding}
		}
		preview.Reason = redactCredential(reason, active.credential).(string)
		if svc.CatalogID == "aliyun" && (tool.Name == "create_server" || tool.Name == "start_server") {
			var saved opsStoredPreview
			_ = json.Unmarshal(call.Preview, &saved)
			ctx = opsconn.WithAliyunQuote(ctx, saved.ServerQuote)
			preview.QuoteRef = saved.QuoteRef
			if saved.ServerQuote != nil && tool.Name == "start_server" {
				args, _ = json.Marshal(map[string]string{"instanceId": saved.ServerQuote.Spec.InstanceID, "region": saved.ServerQuote.Spec.Region})
			}
		}
		raw, err := a.mcp.upstream.opsVendorCall(ctx, svc, call.Member, active.credential, active.binding.UpdatedAt, definition.PreviewTool, args, call.ID)
		if err != nil {
			return preview, err
		}
		if isOpsDeleteTarget(svc.CatalogID, tool.Name) {
			item, err := opsDeleteTarget(svc.CatalogID, args, raw)
			if err != nil {
				return preview, err
			}
			preview.Deletes = []wire.OpsPreviewItem{item}
			fields, _ = json.Marshal(struct {
				Target         wire.OpsPreviewItem
				BindingVersion int64
			}{item, active.binding.UpdatedAt})
		} else if err := json.Unmarshal(raw, &preview); err != nil {
			return preview, err
		}
		if tool.Name == "release_server" && svc.CatalogID == "aliyun" {
			var plan struct {
				DeleteGroups []string `json:"deleteGroups"`
				ReleaseEIPID string   `json:"releaseEipId"`
			}
			if err := json.Unmarshal(raw, &plan); err != nil {
				return preview, err
			}
			preview.Reconcile = &opsconn.ReconcileTarget{DeleteGroups: plan.DeleteGroups, ReleaseEIPID: plan.ReleaseEIPID}
		}
		if preview.ServerQuote != nil {
			spec := preview.ServerQuote.Spec
			preview.Reconcile = &opsconn.ReconcileTarget{Region: spec.Region, InstanceID: spec.InstanceID, NeedsEIP: spec.PublicIP == "eip"}
		}
		if opsRisk(tool) == "cost" && preview.Quote == nil {
			return preview, mcpFailure("ops_upstream_rejected", "")
		}
		connector := opsconn.For(entry, nil)
		if connector != nil && fields == nil {
			fields = connector.HashFields(tool.Name, raw)
			if svc.CatalogID == "aliyun" && (tool.Name == "associate_eip" || tool.Name == "sync_ingress_profile") {
				preview.VendorFields = fields
			}
		}
	}
	if preview.ServerQuote != nil {
		args = nil
	}
	preview.PreviewHash = ext.OpsPreviewHash(tool.Name, args, fields)
	return preview, nil
}

func isOpsDeleteTarget(catalog, tool string) bool {
	return catalog == "postmark" && tool == "delete_domain" || catalog == "cloudflare" && tool == "delete_dns_record"
}

func opsDeleteTarget(catalog string, args, raw json.RawMessage) (wire.OpsPreviewItem, error) {
	if catalog == "postmark" {
		var input struct{ DomainID int64 }
		var target struct {
			ID   int64
			Name string
		}
		if json.Unmarshal(args, &input) != nil || json.Unmarshal(raw, &target) != nil ||
			input.DomainID <= 0 || target.ID != input.DomainID || strings.TrimSpace(target.Name) == "" {
			return wire.OpsPreviewItem{}, errOpsDeleteTarget
		}
		return wire.OpsPreviewItem{Kind: "mail_domain", Name: target.Name}, nil
	}
	var input struct{ ZoneID, RecordID string }
	var target struct {
		ID, Name, Type, Content string
		ZoneID                  string `json:"zone_id"`
	}
	if json.Unmarshal(args, &input) != nil || json.Unmarshal(raw, &target) != nil ||
		input.ZoneID == "" || input.RecordID == "" || target.ID != input.RecordID ||
		target.ZoneID != "" && target.ZoneID != input.ZoneID ||
		strings.TrimSpace(target.Name) == "" || strings.TrimSpace(target.Type) == "" {
		return wire.OpsPreviewItem{}, errOpsDeleteTarget
	}
	return wire.OpsPreviewItem{Kind: "dns_record", Name: target.Name, Detail: &wire.LocalText{
		ZH: target.Type + "，" + target.Content, EN: target.Type + ", " + target.Content,
	}}, nil
}

func (a *App) openOpsCall(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, reason, key string) (opsCall, []string, error) {
	if svc.AddonInstallID != "" && call.AddonVersion == "" {
		install, err := a.addons.getInstall(ctx, svc.AddonInstallID)
		if err != nil {
			return call, nil, err
		}
		call.AddonVersion = install.Version
	}
	store := a.opsCalls()
	call.IdemKey = call.ID
	if key != "" {
		call.IdemKey = opsDigest([]byte(key))
		previous, err := store.exactCall(ctx, call)
		if err == nil {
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
	var previewArgs json.RawMessage
	if svc.AddonInstallID == "" && (svc.CatalogID == "aliyun" || svc.CatalogID == "volcengine") {
		previewArgs = args
	}
	preview.PriorUnknown = priorUnknown
	call.savePreview(preview, previewArgs)
	call.ArgsCT, err = a.sealMCP("ops-call-args|"+call.ID, string(args))
	if err != nil {
		return call, nil, err
	}
	call.Status, call.ExpiresAt = "awaiting_confirmation", call.CreatedAt+opsApprovalTTL.Milliseconds()
	var approvers []string
	if call.Tool == addonInstallOp {
		approvers, err = a.addonInstallApprovers(ctx, svc.Scope, svc.ScopeID, call.Member)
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
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var id string
		if call.SessionID != "" {
			if runID, bot := opsBotRunID(call.SessionID); bot {
				if err := tx.QueryRowContext(ctx, "SELECT run_id FROM kite_bot_runs WHERE owner=? AND run_id=? AND state='running' FOR UPDATE",
					call.Member, runID).Scan(&id); err != nil {
					return mcpFailure("bot_not_found", "")
				}
			} else {
				if err := lockOpsSessionTx(ctx, tx, call.SessionID); err != nil {
					return err
				}
			}
		}
		if call.Tool != addonInstallOp {
			if err := tx.QueryRowContext(ctx, "SELECT id FROM mcp_services WHERE id=? FOR UPDATE", call.ServiceID).Scan(&id); err != nil {
				return err
			}
		}
		previous, err := opsEquivalentCall(ctx, tx, call)
		if err == nil {
			call, reused = previous, true
			return nil
		}
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		if call.SessionID != "" {
			var count int
			if err := tx.QueryRowContext(ctx, `SELECT COUNT(*) FROM ops_calls WHERE session_id=? AND status='awaiting_confirmation' AND expires_at_ms>?`,
				call.SessionID, call.CreatedAt).Scan(&count); err != nil {
				return err
			}
			if count >= 5 {
				return mcpFailure("ops_pending_limit", "")
			}
		}
		if err := insertOpsCall(ctx, tx, call); err != nil {
			return err
		}
		if call.Via == "web" && call.ApproverKind == "self" {
			return nil
		}
		expires := time.UnixMilli(call.ExpiresAt).UTC()
		for _, approver := range approvers {
			body, err := json.Marshal(a.opsCallView(call, svc, approver))
			if err != nil {
				return err
			}
			question := preview.Summary.ZH
			if call.Tool == opsPolicyTool && a.accountAgentLocale(approver) == agenttext.EN {
				question = preview.Summary.EN
			}
			options := []string{"confirm", "reject"}
			card := AgentDecision{ID: opsDecisionPrefix + uuid.NewString(), Owner: approver,
				Question: question, SessionID: call.SessionID, TaskID: call.ActionID,
				AskerCredential: call.AskerCredential,
				Options:         options, Context: string(body), Persistent: true, Status: decisionPending,
				CreatedAt: time.UnixMilli(call.CreatedAt).UTC(), ExpiresAt: &expires}
			if err := insertOpsDecision(ctx, tx, card, call.ID); err != nil {
				return err
			}
			cards = append(cards, card)
		}
		return nil
	})
	if err != nil && call.Tool == addonInstallOp && mcpDuplicate(err) {
		// A concurrent request with the same key won the insert: answer with its
		// call. Install calls do not lock a service row, so this can happen.
		err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
			previous, err := opsEquivalentCall(ctx, tx, call)
			if err == nil {
				call, reused = previous, true
			}
			return err
		})
	}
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
		a.emitDecisionEvent(card.Owner, card, "created")
	}
	return call, ids, nil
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
		CallID: call.ID, ServiceID: call.ServiceID, ServiceName: svc.DisplayName, Tool: call.Tool,
		ToolLabel: a.opsToolLabel(svc.CatalogID, call.Tool, locale), CatalogID: svc.CatalogID,
		Risk: call.Risk, Status: call.Status, Code: call.Code, Kind: "call", SettledBy: call.DecidedBy,
		Who:       wire.OpsActor{Kind: "me", SessionID: call.SessionID, ActionID: call.ActionID},
		CreatedAt: stamp(call.CreatedAt), DecidedAt: stamp(call.DecidedAt), FinishedAt: stamp(call.FinishedAt), ExpiresAt: stamp(call.ExpiresAt),
	}
	if call.SessionID != "" {
		view.Who.Kind = "agent"
		view.Who.Name = agenttext.T(locale, "ops.who.agent", nil)
		if session, ok := a.sessions.Get(call.SessionID); ok {
			if title := strings.TrimSpace(a.sessionDisplayTitle(session)); title != "" {
				view.Who.Name = title
			}
		}
	}
	if task, ok := a.taskOf(call.ActionID); ok && task.Owner == call.Owner && task.DeletedAt == nil && task.hasCodename() {
		view.Who.ActionName = task.Codename
	}
	if svc.Scope != "" && svc.Scope != "user" {
		// 网页按成员筛选靠这个字段对回账号，团队成员这一类仍给账号号。
		view.Who.Kind, view.Who.Name = "member", call.Member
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
func (a *App) opsToolLabel(catalogID, tool string, locale agenttext.Locale) string {
	if tool == opsPolicyTool {
		return agenttext.T(locale, "ops.policy.label", nil)
	}
	if entry, ok := a.mcp.catalog.Find(catalogID); ok {
		if item, ok := entry.Tool(tool); ok {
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
		"structuredContent": wire.OpsNeedsConfirmation{Status: "needs_confirmation", CallID: call.ID, DecisionIDs: decisions, Preview: &preview.OpsPreview},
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
	var upstream *opsconn.UpstreamError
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
	case errors.Is(err, opsconn.ErrInput), errors.Is(err, opsconn.ErrUnknownTool):
		return err.Error()
	case errors.Is(err, opsconn.ErrInstanceMissing):
		return "not_found"
	case errors.Is(err, errOpsDeleteTarget):
		return "ops_upstream_rejected"
	case errors.As(err, &upstream):
		switch upstream.VendorCode {
		case "server_sold_out", "Zone.NotOnSale", "OperationDenied.NoStock", "InsufficientResource", "Insufficient.InstanceCapacity":
			return "server_sold_out"
		case "InsufficientBalance", "InvalidBalance", "Account.Arrearage", "Insufficient.Balance":
			return "server_insufficient_balance"
		case "QuotaExceeded", "QuotaExceeded.Instance", "QuotaExceeded.InstanceType", "QuotaExceeded.MaximumEipInterfaceLimit":
			return "server_quota_exceeded"
		case "AccessDenied", "InvalidAccessKey", "SignatureDoesNotMatch", "OperationDenied.AccountWeakVerified":
			return "ops_permission_denied"
		case "server_billing_unknown", "ops_readback_mismatch":
			return upstream.VendorCode
		case "server_release_blocked", "InvalidOperation.DeletionProtection", "ChargeTypeViolation", "OperationDenied.DeletionProtection",
			"OperationDenied.PrePaid", "InvalidInstance.DeletionProtection", "InvalidInstanceChargeType.NotSupport":
			return "server_release_blocked"
		}
		if upstream.Status == http.StatusForbidden || upstream.Status == http.StatusUnauthorized {
			return "ops_permission_denied"
		}
		return "ops_upstream_rejected"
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
	var input *opsconn.InputFieldError
	if errors.As(err, &input) {
		return input.Field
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

func opsResultStatus(risk string, result json.RawMessage, err error) (string, string) {
	if err != nil {
		var hook opsHookError
		if errors.As(err, &hook) {
			return "failed", hook.Error()
		}
		var upstream *opsconn.UpstreamError
		code := opsFailureCode(err)
		if code == "ops_outcome_unknown" {
			return "unknown", code
		}
		if risk != "read" && (errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) ||
			errors.As(err, &upstream) && upstream.Status >= 500 || code == "mcp_machine_interrupted" ||
			code == "mcp_upstream_unreachable" || code == "mcp_upstream_timeout") {
			return "unknown", "ops_outcome_unknown"
		}
		return "failed", code
	}
	var body struct {
		IsError bool `json:"isError"`
	}
	if json.Unmarshal(result, &body) == nil && body.IsError {
		return "failed", "ops_upstream_rejected"
	}
	return "succeeded", ""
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

func (a *App) executeOpsTool(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, en bool) (json.RawMessage, error) {
	ctx = a.opsCredentialContext(ctx, svc, call.ID)
	ctx, cancel := context.WithTimeout(withMCPEgressActor(ctx, call.Member, "call"), 60*time.Second)
	defer cancel()
	credential, binding, err := a.credentialFor(ctx, svc, call.Member, 0)
	if err != nil {
		return nil, err
	}
	defer credential.Ops.Close()
	return a.executeOpsWithCredential(ctx, call, svc, tool, args, en, credential, binding)
}

func (a *App) executeOpsWithCredential(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, en bool, credential mcpCredential, binding mcpBinding) (json.RawMessage, error) {
	if svc.AddonInstallID != "" {
		var preview opsStoredPreview
		_ = json.Unmarshal(call.Preview, &preview)
		return a.executeAddonTool(ctx, call, svc, tool, args, en, credential, binding, preview.addonFrozenPreview())
	}
	if call.Via == "internal" || a.opsToolInternal(svc, tool.Name) {
		return a.mcp.upstream.opsVendorCall(ctx, svc, call.Member, credential, binding.UpdatedAt, tool.Name, args, call.ID)
	}
	if call.Risk != "read" {
		ctx = context.WithValue(ctx, mcpPreventToolReplay{}, true)
	}
	result, cut, err := a.mcp.upstream.callTool(ctx, svc, call.Member, binding.UpdatedAt, credential, tool.Name, args)
	if call.Risk == "read" && mcpUpstreamStatus(err, http.StatusUnauthorized) && svc.AuthKind == "oauth" {
		credential, binding, err = a.credentialFor(ctx, svc, call.Member, binding.UpdatedAt)
		if err != nil {
			return nil, err
		}
		defer credential.Ops.Close()
		result, cut, err = a.mcp.upstream.callTool(ctx, svc, call.Member, binding.UpdatedAt, credential, tool.Name, args)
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
	if len(result) <= 16<<10 {
		call.Result = result
	}
	override, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	if call.AddonVersion != "" && len(call.ArgsCT) != 0 && (call.Status == "succeeded" || call.Status == "unknown") {
		if service, err := a.mcp.store.getService(override, call.ServiceID); err == nil && service.AddonInstallID != "" {
			install, definition, err := a.addonOpsDefinition(override, service, call.Tool)
			call.retainArgs = err == nil && install.Version == call.AddonVersion && definition.Reconcilable
		}
	}
	if err := a.opsCalls().receipt(override, *call, from); err != nil {
		return err
	}
	a.logOpsCallToAction(override, *call)
	return nil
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
		return call, mcpFailure("mcp_tool_unknown", "")
	}
	if err != nil {
		return call, err
	}
	cardOwner, err := store.approver(ctx, callID, actor)
	if err != nil {
		return call, err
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
	} else if isAddonOperation(call.Tool) {
		svc, err = a.mcpAdminService(ctx, actor, call.ServiceID)
	} else if call.Tool == opsPolicyTool {
		svc, err = a.opsPolicyService(ctx, actor, call.ServiceID)
	} else {
		svc, tool, err = a.authorizeOpsTool(ctx, call.Member, call.ServiceID, call.Tool, true)
	}
	if err != nil {
		return call, err
	}
	var approvers []string
	if call.Tool == addonInstallOp {
		approvers, err = a.addonInstallApprovers(ctx, svc.Scope, svc.ScopeID, call.Member)
	} else {
		approvers, err = a.opsApprovers(ctx, svc, call.Member)
	}
	if err != nil {
		return call, err
	}
	if !slices.Contains(approvers, actor) {
		return opsCall{}, mcpFailure("ops_not_approver", "")
	}
	if call.Tool == opsPolicyTool && !reject {
		return a.applyPolicyCall(ctx, call, svc, actor, previewHash)
	}
	status, answer := "confirmed", "confirm"
	if reject {
		status, answer = "rejected", "reject"
	}
	now := mcpNow()
	var claimed bool
	err = a.mcp.store.transaction(ctx, func(tx *sql.Tx) error {
		var err error
		claimed, err = store.claim(ctx, tx, call, actor, now, status)
		if err != nil || !claimed {
			return err
		}
		ids, err := opsDecisionIDs(ctx, tx, call.ID)
		if err != nil {
			return err
		}
		return answerOpsDecisionCardsTx(ctx, tx, ids, actor, answer, time.UnixMilli(now).UTC())
	})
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
	return a.executeConfirmedOpsCall(ctx, store, call, svc, tool, args, previewHash)
}

func (a *App) executeConfirmedOpsCall(ctx context.Context, store opsCallStore, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, previewHash string) (opsCall, error) {
	var oldPreview opsStoredPreview
	_ = json.Unmarshal(call.Preview, &oldPreview)
	opCtx, cancel := context.WithTimeout(a.opsCredentialContext(ctx, svc, call.ID), 60*time.Second)
	defer cancel()
	credential, binding, err := a.credentialFor(opCtx, svc, call.Member, 0)
	if err != nil {
		persistErr := a.recordOpsOutcome(ctx, &call, nil, err, "confirmed")
		return call, persistErr
	}
	defer credential.Ops.Close()
	preview, err := a.buildOpsPreview(opCtx, call, svc, tool, args, oldPreview.Reason, &opsCredentialExecution{credential, binding})
	var upstream *opsconn.UpstreamError
	targetStale := isOpsDeleteTarget(svc.CatalogID, tool.Name) &&
		(errors.Is(err, errOpsDeleteTarget) || errors.As(err, &upstream) && upstream.Status == http.StatusNotFound) ||
		// A plugin's previewTool reports a changed target with ops_preview_stale.
		svc.AddonInstallID != "" && opsFailureCode(err) == "ops_preview_stale"
	if err != nil && !targetStale && !errors.Is(err, opsconn.ErrAliyunPreviewStale) {
		call.Status, call.Code, call.FinishedAt = "failed", opsFailureCode(err), mcpNow()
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
	} else if oldPreview.Reconcile != nil {
		opCtx = opsconn.WithReconcileTarget(opCtx, *oldPreview.Reconcile)
	}
	opCtx = opsconn.WithAliyunEffect(opCtx, oldPreview.VendorFields)
	if svc.AddonInstallID == "" && preview.ServerQuote != nil {
		opCtx = opsconn.WithAliyunQuote(opCtx, preview.ServerQuote)
		if tool.Name == "start_server" {
			spec := preview.ServerQuote.Spec
			args, _ = json.Marshal(map[string]string{"instanceId": spec.InstanceID, "region": spec.Region})
		}
	}
	changed, err := store.db.ExecContext(ctx, "UPDATE ops_calls SET status='running',preview_json=? WHERE id=? AND status='confirmed'", []byte(call.Preview), call.ID)
	if err := mcpRequireWrite(changed, err); err != nil {
		return call, err
	}
	call.Status = "running"
	result, executionErr := a.executeClaimedOps(opCtx, call, svc, tool, args, credential, binding)
	err = a.recordOpsOutcome(ctx, &call, result, executionErr, "running")
	return call, err
}

func (a *App) executeClaimedOps(ctx context.Context, call opsCall, svc mcpService, tool mcpCatalogTool, args json.RawMessage, credential mcpCredential, binding mcpBinding) (json.RawMessage, error) {
	role := ""
	if svc.AddonInstallID == "" {
		role = tool.Name
	} else if install, definition, err := a.addonOpsDefinition(ctx, svc, tool.Name); err == nil && install.Source == "official" {
		role = definition.Role
	}
	if (role != "create_server" && role != "release_server") || !a.opsToolInternal(svc, tool.Name) {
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
		return nil, opsHookError(opsFailureCode(err))
	}
	defer clear(prepared)
	result, err := a.executeOpsWithCredential(ctx, call, svc, tool, prepared, false, credential, binding)
	if err != nil {
		return result, err
	}
	settled, err := hooks.SettleOpsInternal(ctx, call.ID, input, result)
	if err != nil {
		return result, opsHookError(opsFailureCode(err))
	}
	return settled, nil
}

func (a *App) emitOpsSettlement(ctx context.Context, callID string, changed ...string) {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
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
		if len(changed) != 0 && !slices.Contains(changed, card.id) {
			continue
		}
		d, found, err := a.decisions.GetDecision(ctx, card.owner, card.id)
		if err == nil && found {
			event := "answered"
			if d.Status == decisionWithdrawn {
				event = "withdrawn"
				a.broadcastDecision(card.owner, d)
			} else if d.Status == decisionExpired {
				event = "expired"
			}
			a.emitDecisionEvent(card.owner, d, event)
		}
	}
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
	svc, tool, err := a.authorizeOpsTool(ctx, in.Member, in.ServiceID, in.Tool, true)
	if err != nil {
		return ext.OpsCallOutcome{}, err
	}
	role := tool.Name
	if svc.AddonInstallID != "" {
		install, definition, err := a.addonOpsDefinition(ctx, svc, tool.Name)
		if err != nil || install.Source != "official" {
			return ext.OpsCallOutcome{}, mcpFailure("mcp_tool_unknown", "")
		}
		role = definition.Role
	}
	if svc.Scope != "user" || svc.ScopeID != in.Owner ||
		!(a.opsToolInternal(svc, tool.Name) && (role == "create_server" || role == "release_server") ||
			(role == "quote_server" || role == "release_preview" || role == "preview_release_server") && opsRisk(tool) == "read") {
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
		call.savePreview(opsStoredPreview{ServerQuote: in.ServerQuote, QuoteRef: reference.QuoteID}, args)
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
	if call.Owner != owner || call.Via != "web" && call.Via != "internal" ||
		call.Tool != "create_server" && call.Tool != "release_server" {
		return ext.OpsCallOutcome{}, mcpFailure("ops_not_approver", "")
	}
	call, err = h.app.answerOpsCall(ctx, callID, actor, previewHash, reject)
	return opsOutcome(call), err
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
		(status IN ('confirmed','running') AND COALESCE(decided_at_ms,created_at_ms)<=?)
		ORDER BY created_at_ms,id LIMIT 100`,
		opsSweeperExpiry(now, a.opsEnabled()), a.opsEnabled(), now.UnixMilli(), max(now.Add(-opsRunTTL).UnixMilli(), startup.UnixMilli()))
	calls, err := mcpRows(rows, err, scanOpsCall)
	if err == nil {
		for _, call := range calls {
			previous := call.Status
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
					a.emitOpsSettlement(ctx, call.ID)
				}
			}
		}
	}
	if a.opsEnabled() {
		a.reconcileOpsCalls(ctx, now)
	}
	_, _ = store.db.ExecContext(ctx, `UPDATE ops_calls SET args_ct=NULL
		WHERE status IN ('unknown','succeeded') AND args_ct IS NOT NULL AND finished_at_ms<?`, now.Add(-opsReconcileWindow).UnixMilli())
	cutoff := now.Add(-opsRetention).UnixMilli()
	_ = a.mcp.store.deleteOpsCalls(ctx, "SELECT id FROM ops_calls WHERE created_at_ms<? AND tool<>? LIMIT 1000", cutoff, addonDefaultInstallOp)
	a.sweepAddonPreparations(ctx, now)
	if a.addons.db != nil {
		if err := a.addons.sweepIcons(ctx, now); err != nil {
			a.log.Warn("Plugin icons could not be swept", zap.Error(err))
		}
	}
	a.sweepAddonRevocations(ctx)
	a.retryRecoverableAddons(ctx, now)
	a.retryOpsAddonBackfill(ctx, now)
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
	rows, err := store.db.QueryContext(ctx, "SELECT "+opsCallColumns+` FROM ops_calls
		WHERE finished_at_ms>=? AND (status='unknown' OR (status='succeeded' AND args_ct IS NOT NULL) OR (status='succeeded' AND tool='release_server'
		AND JSON_LENGTH(JSON_EXTRACT(preview_json,'$.reconcile.deleteGroups'))>0))
		ORDER BY finished_at_ms,id LIMIT 50`, now.Add(-opsReconcileWindow).UnixMilli())
	unknown, err := mcpRows(rows, err, scanOpsCall)
	if err != nil {
		return
	}
	for _, call := range unknown {
		svc, err := a.mcp.store.getService(ctx, call.ServiceID)
		if err != nil {
			continue
		}
		if svc.AddonInstallID != "" {
			a.reconcileAddonCall(ctx, svc, call)
			continue
		}
		entry, found := a.mcp.catalog.Find(svc.CatalogID)
		tool, _ := entry.Tool(call.Tool)
		if !found || !tool.Reconcilable {
			continue
		}
		func() {
			var preview opsStoredPreview
			_ = json.Unmarshal(call.Preview, &preview)
			callCtx, cancel := context.WithTimeout(a.opsCredentialContext(ctx, svc, call.ID), 8*time.Second)
			defer cancel()
			cred, _, err := a.credentialFor(callCtx, svc, call.Member, 0)
			if err != nil {
				return
			}
			defer cred.Ops.Close()
			connector := opsconn.For(entry, func(req *http.Request) (*http.Response, error) {
				return a.mcp.upstream.outbound.do(svc.outboundFor(call.Member, "call"), req)
			})
			if connector == nil {
				return
			}
			if preview.Reconcile != nil {
				callCtx = opsconn.WithReconcileTarget(callCtx, *preview.Reconcile)
			}
			callCtx = opsconn.WithAliyunQuote(callCtx, preview.ServerQuote)
			outcome, err := connector.Reconcile(callCtx, cred.Ops, call.Tool, call.ID)
			if err != nil || outcome.Status != "succeeded" && outcome.Status != "failed" {
				return
			}
			if call.Status == "succeeded" {
				if preview.Reconcile == nil {
					return
				}
				preview.Reconcile.DeleteGroups = nil
				raw, err := json.Marshal(preview)
				if err == nil {
					_, _ = store.db.ExecContext(ctx, "UPDATE ops_calls SET preview_json=? WHERE id=? AND status='succeeded'", raw, call.ID)
				}
				return
			}
			call.Status, call.Code, call.FinishedAt = outcome.Status, "", now.UnixMilli()
			if len(outcome.Result) <= 16<<10 {
				call.Result = outcome.Result
			}
			if err := store.receipt(ctx, call, "unknown"); err == nil {
				a.emitOpsSettlement(ctx, call.ID)
			}
		}()
	}
}
