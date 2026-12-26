package relay

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"maps"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"go.uber.org/zap"

	"github.com/lumenlanai/kite/kit/agenttext"
	"github.com/lumenlanai/kite/kit/textx"
	"github.com/lumenlanai/kite/notify"
	"github.com/lumenlanai/kite/wire"
)

// A grant lets an agent start a run without asking again, while everything but
// the version is what the user last confirmed. Only the user makes one, from a
// run of theirs that succeeded.

const (
	flowGrantMaxRuns = 100
	flowGrantMaxDays = 30
	flowGrantListed  = 50
)

// errFlowGrantGone: the grant could not be used after all, so the run is asked
// about instead.
var errFlowGrantGone = errors.New("flow grant cannot be used")

// An agent starts only a plainly written version, so that one version has one
// spelling. A range is such a version, or one ending at a "." or "-" followed by
// "*".
var (
	flowVersionPlain = regexp.MustCompile(`^[0-9][a-z0-9.-]*$`)
	flowVersionRange = regexp.MustCompile(`^[0-9][a-z0-9.-]*$|^[0-9][a-z0-9.-]*[.-]\*$|^[0-9][.-]\*$`)
)

// flowPinned is what a grant holds a request to.
type flowPinned struct {
	Definition string            `json:"definition"`
	Inputs     map[string]string `json:"inputs"` // all but the version
	Steps      []flowPin         `json:"steps"`
}

func flowPinnedOf(frozen flowFrozen) (flowPinned, error) {
	raw, err := json.Marshal(frozen.Definition)
	out := flowPinned{Definition: opsDigest(raw), Inputs: map[string]string{}, Steps: flowPins(frozen)}
	maps.Copy(out.Inputs, frozen.Plan.Inputs)
	for _, input := range frozen.Definition.Inputs {
		if input.Role == "version" {
			delete(out.Inputs, input.ID)
		}
	}
	return out, err
}

// flowVersionIn matches a version against a range: the version itself, or a
// prefix ending in "*".
func flowVersionIn(pattern, version string) bool {
	if !flowVersionPlain.MatchString(version) {
		return false
	}
	if prefix, ok := strings.CutSuffix(pattern, "*"); ok {
		return strings.HasPrefix(version, prefix)
	}
	return version == pattern
}

type flowGrantRow struct {
	wire.FlowGrant
	pinned                 flowPinned
	expiresAt, revokedAtMs int64
}

const flowGrantColumns = "id,flow_id,flow_version,base_run_id,pinned,versions,max_runs,used_runs,cap_minor,currency,expires_at_ms,revoked_at_ms"

func scanFlowGrant(row interface{ Scan(...any) error }) (flowGrantRow, error) {
	var g flowGrantRow
	var pinned []byte
	var revoked sql.NullInt64
	err := row.Scan(&g.GrantID, &g.FlowID, &g.FlowVersion, &g.BaseRunID, &pinned, &g.Versions, &g.MaxRuns, &g.UsedRuns,
		&g.Cap.AmountMinor, &g.Cap.Currency, &g.expiresAt, &revoked)
	if err != nil {
		return g, err
	}
	g.revokedAtMs, g.ExpiresAt = revoked.Int64, flowTime(g.expiresAt)
	return g, json.Unmarshal(pinned, &g.pinned)
}

func (a *App) flowGrants(ctx context.Context, where string, args ...any) ([]flowGrantRow, error) {
	rows, err := a.sqlDB().QueryContext(ctx, "SELECT "+flowGrantColumns+" FROM app_flow_grants WHERE "+where, args...)
	return mcpRows(rows, err, scanFlowGrant)
}

// spent is why a grant no longer starts anything, "" while it may.
func (g flowGrantRow) spent(now int64) string {
	switch {
	case g.revokedAtMs != 0:
		return "revoked"
	case g.expiresAt <= now:
		return "expired"
	case g.UsedRuns >= g.MaxRuns:
		return "used_up"
	}
	return ""
}

// flowApprovalMissing names a connection a step uses that the user may not
// approve, "" when there is none.
func (a *App) flowApprovalMissing(ctx context.Context, owner string, pins []flowPin) (string, error) {
	for _, pin := range pins {
		if pin.Risk == "read" || pin.ServiceID == "" {
			continue
		}
		service, err := a.mcp.store.getService(ctx, pin.ServiceID)
		if errors.Is(err, sql.ErrNoRows) {
			continue // gone: that is a change, not a matter of who approves
		}
		if err != nil {
			return "", err
		}
		approvers, err := a.opsApprovers(ctx, service, owner)
		if err != nil && mcpFailureCode(err) != "ops_not_approver" {
			return "", err
		}
		if !slices.Contains(approvers, owner) {
			return a.withServiceLabel(ctx, service).DisplayName, nil
		}
	}
	return "", nil
}

// grantState is what a grant is worth now.
func (a *App) grantState(ctx context.Context, owner string, g flowGrantRow) (string, error) {
	if state := g.spent(a.flowNow()); state != "" {
		return state, nil
	}
	changed, err := a.flowDrift(ctx, owner, g.FlowID, g.FlowVersion, g.pinned.Steps)
	if err != nil {
		return "", err
	}
	missing, err := a.flowApprovalMissing(ctx, owner, g.pinned.Steps)
	if err != nil {
		return "", err
	}
	if len(changed) != 0 || missing != "" {
		return "changed", nil
	}
	return "active", nil
}

// matchFlowGrant finds the grant that covers exactly this request. It reads
// without a lock: the count is taken again with the run.
func (a *App) matchFlowGrant(ctx context.Context, owner string, frozen flowFrozen) (*flowGrantRow, error) {
	if a.sqlDB() == nil || frozen.Latest == 0 {
		return nil, nil
	}
	grants, err := a.flowGrants(ctx, "owner=? AND flow_id=? ORDER BY created_at_ms DESC,id LIMIT ?", owner, frozen.Plan.FlowID, flowGrantListed)
	if err != nil || len(grants) == 0 {
		return nil, err
	}
	now, err := flowPinnedOf(frozen)
	if err != nil {
		return nil, err
	}
	limits, version := frozen.Plan.Cap, frozen.versionLabel()
	worst := limits.Compute.AmountMinor + limits.Disk.AmountMinor + limits.Traffic.AmountMinor
	if len(frozen.Plan.Blockers) != 0 || slices.ContainsFunc(frozen.Plan.Asks, func(ask wire.FlowAsk) bool { return ask.Separate }) ||
		frozen.Definition.Kind == wire.FlowKindRelease && frozen.Plan.ReleasedBefore {
		return nil, nil
	}
	for _, g := range grants {
		if g.spent(a.flowNow()) == "" && g.FlowVersion == frozen.Plan.Version && g.FlowVersion == frozen.Latest &&
			g.pinned.Definition == now.Definition && slices.Equal(g.pinned.Steps, now.Steps) &&
			maps.Equal(g.pinned.Inputs, now.Inputs) && flowVersionIn(g.Versions, version) &&
			g.Cap.Currency == limits.Total.Currency && worst <= g.Cap.AmountMinor {
			return &g, nil
		}
	}
	return nil, nil
}

// claimFlowGrant takes one use of a grant in the transaction that makes the run.
// The grant's row is locked first, so two requests cannot both take the last
// use, or release one version twice.
func claimFlowGrant(ctx context.Context, tx *sql.Tx, grantID string, run flowRun) error {
	g, err := scanFlowGrant(tx.QueryRowContext(ctx, "SELECT "+flowGrantColumns+" FROM app_flow_grants WHERE id=? AND owner=? FOR UPDATE",
		grantID, run.Owner))
	if errors.Is(err, sql.ErrNoRows) || err == nil && g.spent(run.CreatedAt) != "" {
		return errFlowGrantGone
	}
	if err != nil {
		return err
	}
	if run.Kind == wire.FlowKindRelease {
		var released bool
		if err := tx.QueryRowContext(ctx, "SELECT EXISTS(SELECT 1 FROM app_flow_runs WHERE owner=? AND product_id=? AND kind=? AND version_label=? AND grant_id<>'')",
			run.Owner, run.ProductID, run.Kind, run.VersionLabel).Scan(&released); err != nil {
			return err
		}
		if released {
			return errFlowGrantGone
		}
	}
	_, err = tx.ExecContext(ctx, "UPDATE app_flow_grants SET used_runs=used_runs+1,last_version=? WHERE id=?", run.VersionLabel, grantID)
	return err
}

// grantedRun starts a run under a grant, already confirmed by the user who made
// it. Every check before a step is sent still applies.
func grantedRun(run flowRun, frozen flowFrozen, events []wire.FlowEvent, g flowGrantRow) (flowRun, []wire.FlowEvent) {
	t := &flowTx{now: run.CreatedAt, run: run, frozen: frozen}
	t.approve(run.Owner)
	t.run.GrantID, t.run.CapMinor = g.GrantID, min(t.run.CapMinor, g.Cap.AmountMinor)
	return t.run, append(slices.Clone(events), t.events...)
}

// noteGrantedRun tells the user a run started on its own.
func (a *App) noteGrantedRun(ctx context.Context, run flowRun, frozen flowFrozen) {
	locale := a.accountAgentLocale(run.Owner)
	p := agenttext.P{"what": flowProductVersion(frozen, run.VersionLabel)}
	title := agenttext.T(locale, "flow.granted.title."+run.Kind, p)
	body := textx.SanitizeForNotify(agenttext.T(locale, "flow.granted.body", p), notifySummaryRunes)
	payload := map[string]string{"noticeKind": "flow_started", "runId": run.ID}
	deeplink := ""
	if session, ok := a.sessions.Get(run.NotifySession); ok {
		payload["sessionId"], payload["machineId"] = session.ID, session.MachineID
		deeplink = kiteSessionDeeplink(session.ID)
	}
	if isDevEscapeActor(run.Owner) {
		return
	}
	key := "kite:flow.granted:" + run.ID
	if a.notifyEnabled() {
		raw, _ := json.Marshal(payload)
		emitCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 3*time.Second)
		defer cancel()
		if _, _, err := a.notify.Emit(emitCtx, notify.EmitInput{AccountID: run.Owner, Type: notify.TypeAgentNotice,
			Category: notify.CategorySession, Title: title, Body: body, Payload: raw, DedupeKey: key}); err != nil {
			a.log.Warn("A started run was not noted", zap.String("run", run.ID), zap.Error(err))
		}
	}
	if a.pushNotifier != nil {
		a.pushNotifier.Dispatch(pushEvent{UserID: run.Owner, Product: "kite", NotifType: notify.TypeAgentNotice, Title: title,
			Body: body, Deeplink: deeplink, DedupeKey: key, ThreadID: run.ID, TS: time.Now().Unix()})
	}
}

func flowGrantRefused(reason, service string) error {
	refused := flowRefusal(wire.FlowErrGrantUnavailable)
	refused.Reason, refused.ServiceName = reason, service
	return refused
}

// flowFixedDelete reports whether a step deletes something named before the run
// rather than something the run made.
func flowFixedDelete(frozen flowFrozen) bool {
	return slices.ContainsFunc(frozen.Steps, func(held flowFrozenStep) bool {
		step, _ := flowGroupStep(frozen.Definition, held.Group, held.StepID)
		deletes := held.Risk == "delete" || step.Tool != nil && step.Tool.Deletes != nil
		return deletes && (len(held.Deletes) != 0 || len(flowRefs(step)) == 0)
	})
}

// createFlowGrant lets agents start this run's flow again. The user's identity
// and operation password are checked by the caller.
func (a *App) createFlowGrant(ctx context.Context, owner string, in wire.FlowGrantRequest) (wire.FlowGrant, error) {
	var none wire.FlowGrant
	run, _, err := a.flowStore().get(ctx, owner, in.RunID)
	if errors.Is(err, errFlowMissing) {
		return none, flowRefusal(wire.FlowErrNotFound)
	}
	if err != nil {
		return none, err
	}
	// The run the grant is based on is one the user confirmed themselves.
	if run.State != wire.FlowRunSucceeded || run.ConfirmedBy != owner || run.GrantID != "" || a.sqlDB() == nil {
		return none, flowGrantRefused("run_not_confirmed", "")
	}
	var frozen flowFrozen
	if err := json.Unmarshal([]byte(run.Plan), &frozen); err != nil {
		return none, err
	}
	def := frozen.Definition
	switch {
	case flowFixedDelete(frozen):
		return none, flowGrantRefused("fixed_delete", "")
	case def.Kind == wire.FlowKindRelease && len(def.Undo) == 0:
		return none, flowGrantRefused("no_undo", "")
	case run.VersionLabel == "":
		return none, flowGrantRefused("no_version", "")
	}
	pinned, err := flowPinnedOf(frozen)
	if err != nil {
		return none, err
	}
	changed, err := a.flowDrift(ctx, owner, run.FlowID, run.Version, pinned.Steps)
	if err != nil {
		return none, err
	}
	service, err := a.flowApprovalMissing(ctx, owner, pinned.Steps)
	if err != nil {
		return none, err
	}
	if service != "" {
		return none, flowGrantRefused("not_approver", service)
	}
	if len(changed) != 0 {
		return none, flowGrantRefused("changed", "")
	}
	refused := flowRefusal(wire.FlowErrInvalid)
	bad := func(field string, ok bool) {
		if !ok {
			refused.Problems = append(refused.Problems, wire.FlowProblem{Field: field, Code: "invalid"})
		}
	}
	bad("versions", len(in.Versions) <= 64 && flowVersionRange.MatchString(in.Versions))
	bad("maxRuns", in.MaxRuns >= 1 && in.MaxRuns <= flowGrantMaxRuns)
	bad("cap", in.Cap.Currency == def.Limits.Cost.Currency && in.Cap.AmountMinor >= 0 && in.Cap.AmountMinor <= def.Limits.Cost.AmountMinor)
	bad("days", in.Days >= 1 && in.Days <= flowGrantMaxDays)
	if len(refused.Problems) != 0 {
		return none, refused
	}
	raw, err := json.Marshal(pinned)
	if err != nil {
		return none, err
	}
	now := a.flowNow()
	g := flowGrantRow{expiresAt: now + int64(in.Days)*24*time.Hour.Milliseconds(), FlowGrant: wire.FlowGrant{
		GrantID: "gr_" + newOpsID(flowMoment(now))[3:], FlowID: run.FlowID, FlowVersion: run.Version, BaseRunID: run.ID,
		Versions: in.Versions, MaxRuns: in.MaxRuns, Cap: in.Cap, State: "active"}}
	g.ExpiresAt = flowTime(g.expiresAt)
	_, err = a.sqlDB().ExecContext(ctx, "INSERT INTO app_flow_grants (id,owner,flow_id,flow_version,base_run_id,pinned,versions,max_runs,cap_minor,currency,expires_at_ms,created_at_ms) VALUES ("+mcpSQLSlots(12)+")",
		g.GrantID, owner, g.FlowID, g.FlowVersion, g.BaseRunID, raw, g.Versions, g.MaxRuns, g.Cap.AmountMinor, g.Cap.Currency, g.expiresAt, now)
	if err == nil {
		a.auditFlowGrant(owner, "created", g.FlowGrant)
	}
	return g.FlowGrant, err
}

func (a *App) postFlowGrant(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	if !ok || !a.requireOpPassword(c, owner) {
		return
	}
	var in wire.FlowGrantRequest
	if err := c.ShouldBindJSON(&in); err != nil {
		writeFlowError(c, flowRefusal(wire.FlowErrInvalid))
		return
	}
	grant, err := a.createFlowGrant(c.Request.Context(), owner, in)
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, grant)
}

// getFlowGrants lists the newest grants, of one flow with ?flowId=.
func (a *App) getFlowGrants(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, false)
	if !ok {
		return
	}
	list, err := a.listFlowGrants(c.Request.Context(), owner, c.Query("flowId"))
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, list)
}

func (a *App) listFlowGrants(ctx context.Context, owner, flowID string) (wire.FlowGrantList, error) {
	out := wire.FlowGrantList{Grants: []wire.FlowGrant{}}
	if a.sqlDB() == nil {
		return out, flowUnavailable()
	}
	ctx = withPluginIndex(ctx)
	grants, err := a.flowGrants(ctx, "owner=? AND (?='' OR flow_id=?) ORDER BY created_at_ms DESC,id LIMIT ?", owner, flowID, flowID, flowGrantListed)
	if err != nil {
		return out, err
	}
	for _, g := range grants {
		if g.State, err = a.grantState(ctx, owner, g); err != nil {
			return out, err
		}
		out.Grants = append(out.Grants, g.FlowGrant)
	}
	return out, nil
}

// deleteFlowGrant takes a grant back, with ?grantId=. Runs it started go on.
func (a *App) deleteFlowGrant(c *gin.Context) {
	owner, ok := a.mcpWebActor(c, true)
	if !ok {
		return
	}
	grant, err := a.revokeFlowGrant(c.Request.Context(), owner, c.Query("grantId"))
	if err != nil {
		writeFlowError(c, err)
		return
	}
	c.JSON(http.StatusOK, grant)
}

func (a *App) revokeFlowGrant(ctx context.Context, owner, id string) (wire.FlowGrant, error) {
	var none wire.FlowGrant
	if a.sqlDB() == nil {
		return none, flowUnavailable()
	}
	result, err := a.sqlDB().ExecContext(ctx, "UPDATE app_flow_grants SET revoked_at_ms=? WHERE id=? AND owner=? AND revoked_at_ms IS NULL",
		a.flowNow(), id, owner)
	if err != nil {
		return none, err
	}
	revoked, err := result.RowsAffected()
	if err != nil {
		return none, err
	}
	g, err := scanFlowGrant(a.sqlDB().QueryRowContext(ctx, "SELECT "+flowGrantColumns+" FROM app_flow_grants WHERE id=? AND owner=?", id, owner))
	switch {
	case errors.Is(err, sql.ErrNoRows):
		return none, flowRefusal(wire.FlowErrNotFound)
	case err != nil:
		return none, err
	}
	g.State = "revoked"
	if revoked != 0 {
		a.auditFlowGrant(owner, "revoked", g.FlowGrant)
	}
	return g.FlowGrant, nil
}
