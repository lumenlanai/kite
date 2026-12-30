package relay

import (
	"context"
	"encoding/json"
	"errors"
	"sort"
	"strconv"
	"strings"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/digest"
	"github.com/lumenlanai/kite/kit/jsonx"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// approvalAskPrefix：卡上问题句（服务端原文，推送与智能体读回都用它）的目录键前缀，键是 approval.ask.<kind>[.<variant>]。
const approvalAskPrefix = "approval.ask."

func approvalAsk(kind, variant string, p agenttext.P) string {
	key := approvalAskPrefix + kind
	if variant != "" {
		key += "." + variant
	}
	return agenttext.T(agenttext.ZH, key, p)
}

type consentInput struct {
	Key         string
	Tool        string
	Fingerprint string
	Raw         json.RawMessage
}

func (a *App) consentToolInput(ctx context.Context, c agentCredential, tool string, raw json.RawMessage) (consentInput, error) {
	var fields map[string]json.RawMessage
	if json.Unmarshal(raw, &fields) != nil || fields == nil {
		return consentInput{}, errInvalidArguments
	}
	if _, found := fields["confirmationToken"]; found {
		return consentInput{}, errors.New("confirmation_moved")
	}
	var key string
	if encoded, found := fields["idempotencyKey"]; found {
		if json.Unmarshal(encoded, &key) != nil || len(key) > 160 {
			return consentInput{}, errInvalidArguments
		}
		delete(fields, "idempotencyKey")
	}
	raw, _ = json.Marshal(fields)
	fingerprint := digest.JSON([]string{tool, string(raw)})
	if key = strings.TrimSpace(key); key == "" {
		derived, err := a.derivedKeys.resolve(ctx, c.Owner, c.ID, tool, fingerprint)
		if err != nil {
			return consentInput{}, err
		}
		key = derived.Key
	}
	return consentInput{Key: key, Tool: tool, Fingerprint: fingerprint, Raw: raw}, nil
}

func (a *App) lookupConsent(ctx context.Context, c agentCredential, kind string, input consentInput) (string, map[string]any, error) {
	for n := 0; ; n++ {
		id := approvalDecisionID(c.Owner, c.ID, kind+":"+input.Key+"#"+strconv.Itoa(n))
		ap, found, err := a.actionGrants.getApproval(ctx, id)
		if err != nil {
			return "", nil, errors.New("request_unavailable")
		}
		if !found {
			return id, nil, nil
		}
		if ap.Owner != c.Owner || ap.Kind != kind || ap.Payload.Fingerprint != input.Fingerprint {
			return "", nil, errors.New("idempotency_key_reused")
		}
		d, found, err := a.decisions.GetDecision(ctx, c.Owner, id)
		if err != nil || !found {
			return "", nil, errors.New("request_unavailable")
		}
		if consentReplayable(ap.Outcome) {
			markToolReplay(ctx, d.CreatedAt)
			result := consentToolResult(d, ap, nil)
			result["replayed"] = true
			return id, result, nil
		}
		if c.App != nil {
			// An application request key names one card. Terminal outcomes such as
			// declined, withdrawn or expired stay on that card instead of issuing a
			// new one; a different request with the same key is refused above.
			markToolReplay(ctx, d.CreatedAt)
			result := consentToolResult(d, ap, nil)
			result["replayed"] = true
			return id, result, nil
		}
	}
}

// consentReplayable：同一个幂等键再来时，这张卡仍然算数、应当原样回它——在等用户、在执行、已执行、结果未知，
// 或者用户同意后因为可以重试的原因没执行成（凭原卡重试，不另发一张让用户再批）。
func consentReplayable(o *actionApprovalOutcome) bool {
	return o == nil || o.Status == "applying" || o.Status == "started" || o.Status == "applied" || o.Status == "unknown" || approvalCanRetry(o)
}

// replayKeyedConsent 在派发前的校验与写入之前，按幂等键找回仍然算数的那张卡并原样返回；没有就回 nil，调用方照常往下走。
// same 判断卡里记的是不是同一件事（不是就不回放，让正常路径报 idempotency_key_reused）。只读，不发卡、不执行。
func (a *App) replayKeyedConsent(ctx context.Context, c agentCredential, kind, key string, same func(actionApproval) bool) (map[string]any, error) {
	for n := 0; ; n++ {
		id := approvalDecisionID(c.Owner, c.ID, kind+":"+key+"#"+strconv.Itoa(n))
		ap, found, err := a.actionGrants.getApproval(ctx, id)
		if err != nil {
			return nil, errors.New("request_unavailable")
		}
		if !found || ap.Owner != c.Owner || ap.Kind != kind || !same(ap) {
			return nil, nil
		}
		if !consentReplayable(ap.Outcome) {
			continue
		}
		d, found, err := a.decisions.GetDecision(ctx, c.Owner, id)
		if err != nil || !found {
			return nil, errors.New("request_unavailable")
		}
		markToolReplay(ctx, d.CreatedAt)
		result := consentToolResult(d, ap, nil)
		result["replayed"] = true
		return result, nil
	}
}

func consentToolResult(d AgentDecision, ap actionApproval, preview any) map[string]any {
	status := d.Status
	if ap.Outcome != nil {
		status = ap.Outcome.Status
	}
	out := map[string]any{
		"status": "user_decision_required", "decisionId": d.ID, "decisionStatus": status,
		"expiresAt": d.ExpiresAt, "kind": ap.Kind, "hint": approvalWaitHint,
	}
	if preview != nil {
		out["preview"] = preview
	}
	if ap.Outcome != nil {
		out["outcome"] = ap.Outcome
		if approvalCanRetry(ap.Outcome) {
			out["hint"] = approvalRetryHint()
		}
	}
	return out
}

func consentInitiator(c agentCredential) *approvalInitiator {
	initiator := &approvalInitiator{ID: c.ID, Kind: "credential", Credential: c.ID, Machines: c.Machines}
	switch {
	case callerSessionOf(c) != "":
		initiator.Kind, initiator.Credential = "session", ""
	case c.ClientID != "":
		initiator.Kind, initiator.Credential = "delegated", ""
		initiator.ClientID = c.ClientID
	case strings.HasPrefix(c.ID, "user:"):
		initiator.Kind, initiator.Credential = "user", ""
	}
	return initiator
}

func (a *App) checkApprovalInitiator(ctx context.Context, ap actionApproval) error {
	if app := ap.Payload.App; app != nil {
		install, err := a.addons.getInstall(ctx, app.InstallID)
		if err != nil || install.State != "active" || a.appInstallRevoked(ctx, install) != nil {
			return addonProblem{Code: wire.AppErrUnavailable}
		}
		allowed, err := a.appPermissionAllowed(ctx, ap.Owner, app.InstallID, app.Permission)
		if err != nil {
			return errors.New("storage_unavailable")
		}
		if !allowed {
			return addonProblem{Code: wire.AppErrPermissionRequired, Permission: app.Permission}
		}
	}
	initiator := ap.Payload.Initiator
	if initiator == nil {
		return nil
	}
	if initiator.Credential != "" {
		credential, found, err := a.agentAuth.loadCredentialCA1(ctx, ca1CredentialKey{ID: initiator.Credential, Owner: ap.Owner})
		if err != nil {
			return errors.New("storage_unavailable")
		}
		if !found || credential.Revoked || !a.agentAuth.now().Before(credential.ExpiresAt) {
			return errors.New("initiator_revoked")
		}
	}
	for _, id := range ap.Payload.MachineIDs {
		if len(initiator.Machines) != 0 && !grantListHas(initiator.Machines, id) {
			return errors.New("machine_denied")
		}
	}
	return nil
}

func (a *App) createConsent(ctx context.Context, c agentCredential, id string, input consentInput, ap actionApproval,
	frozen, preview any, question, detail string) (any, error) {
	if marked, _ := ctx.Value(appActionExecutionKey{}).(bool); marked {
		return nil, errors.New("preview_stale")
	}
	host, _ := a.sessions.Get(callerSessionOf(c))
	ap.Payload.Fingerprint = input.Fingerprint
	if ap.Payload.Initiator == nil {
		ap.Payload.Initiator = consentInitiator(c)
	}
	if c.App != nil {
		tool := input.Tool
		if tool == "" && ap.Payload.App != nil {
			tool = ap.Payload.App.Tool
		}
		ap.Payload.App = &approvalApp{
			InstallID: c.App.InstallID, Permission: c.App.Permission, Tool: tool,
			Title: c.App.Title, ThirdParty: c.App.ThirdParty,
		}
	}
	var err error
	ap.Payload.Frozen, err = json.Marshal(frozen)
	if err != nil {
		return nil, errors.New("request_unavailable")
	}
	d, err := a.createApprovalDecision(ctx, c.Owner, host, id, ap, question, detail)
	if err != nil {
		return nil, err
	}
	got, ok := a.approvalOf(d.ID)
	if !ok {
		return nil, errors.New("request_unavailable")
	}
	return consentToolResult(d, got, preview), nil
}

// approvalCaller rebuilds the credential an approval was requested with. It
// restores the application bridge identity as well, so an approved tool call
// from an application is not treated as a different caller.
func approvalCaller(d AgentDecision, ap actionApproval) agentCredential {
	c := agentCredential{Owner: d.Owner}
	if initiator := ap.Payload.Initiator; initiator != nil {
		c.ID, c.ClientID, c.Machines = initiator.ID, initiator.ClientID, initiator.Machines
	}
	if app := ap.Payload.App; app != nil {
		c.App = &ext.AppBridge{
			InstallID: app.InstallID, Permission: app.Permission, Title: app.Title, ThirdParty: app.ThirdParty,
		}
	}
	return c
}

func approvalFailure(err error) actionApprovalOutcome {
	code := approvalErrCode(err)
	out := actionApprovalOutcome{Status: "failed", Code: code}
	switch code {
	case "version_conflict", "handoff_conflict", "grant_changed", "settings_changed_since_preview", errPolicyConflict:
		out.Code, out.Cause = "preview_stale", code
	case "machine.offline":
		out.Code, out.Cause = "machine_offline", code
	}
	out.Retryable = approvalRetryable(out.Code)
	return out
}

func decodeFrozenApproval[T any](ap actionApproval) (T, error) {
	var frozen T
	if jsonx.DecodeStrict(ap.Payload.Frozen, &frozen) != nil {
		return frozen, errors.New("invalid_approval")
	}
	return frozen, nil
}

func approvalSessionBasis(sessions []Session) string {
	basis := make([]frozenSessionControl, 0, len(sessions))
	for _, session := range sessions {
		basis = append(basis, frozenSessionControl{
			SessionID: session.ID, MachineID: session.MachineID,
			Owner: session.StartedBy, RunID: session.RunID, Running: session.Running,
		})
	}
	sort.Slice(basis, func(i, j int) bool { return basis[i].SessionID < basis[j].SessionID })
	return digest.JSON(basis)
}

func (a *App) checkConsentDecisionScope(ctx context.Context, c agentCredential, name string, raw json.RawMessage) error {
	scopes := ecosystemAgentScopes(c.Scopes)
	if !consentDecisionTool(name) || !hasScope(scopes, "sessions.write") || hasScope(scopes, "review.request") {
		return nil
	}
	if callerSessionOf(c) != "" || strings.HasPrefix(c.ID, "user:") {
		return nil
	}
	var input struct {
		DecisionID  string   `json:"decisionId"`
		DecisionIDs []string `json:"decisionIds"`
	}
	if json.Unmarshal(raw, &input) != nil {
		return errInvalidArguments
	}
	decisionIDs := input.DecisionIDs
	if name != sessiontools.WaitEvents {
		decisionIDs = []string{input.DecisionID}
	}
	if len(decisionIDs) == 0 && !hasScope(scopes, "machines.read") {
		return errors.New("scope_denied")
	}
	for _, id := range decisionIDs {
		if !isApprovalRef(id) {
			return errors.New("not_found")
		}
		d, found, err := a.decisions.GetDecision(ctx, c.Owner, id)
		if err != nil {
			return errors.New("request_unavailable")
		}
		if !found || !decisionAskedBy(c, d) {
			return errors.New("not_found")
		}
	}
	return nil
}
