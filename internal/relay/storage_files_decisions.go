package relay

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/lumenlanai/kite/ext"
	"github.com/lumenlanai/kite/kit/ids"
	sessiontools "github.com/lumenlanai/kite/mcptools"
	"github.com/lumenlanai/kite/wire"
)

// archiveDeleteActor 标记由「删除这份归档」建的清理单（写在 actor_id）。旧版应用删归档是建单后直接确认，
// 不带票也不带摘要；只有这种单照旧能办，通用预览写不出它。
const archiveDeleteActor = "archive_delete"

func isArchiveDeleteTicket(t storageCleanup) bool {
	return t.ActorKind == "user" && t.ActorID == archiveDeleteActor && t.Mode == "trash" &&
		len(t.Items) == 1 && t.Items[0].Kind == "archive"
}
func isStorageDecision(id string) bool { return strings.HasPrefix(id, "sc_") }

// storageGroupHead reports a machine removal's group as seen by its first ticket.
func storageGroupHead(t storageCleanup) bool { return t.ActorKind == "user" && t.DecisionID == t.ID }

// storageCardMax bounds the items and results a card carries; the totals are in Group.
const storageCardMax = 100

func storageDecisionView(t storageCleanup) decisionView {
	status := decisionPending
	if t.State == "expired" {
		status = decisionExpired
	} else if t.State != "awaiting_user" && !(t.State == "previewed" && storageGroupHead(t)) {
		status = decisionAnswered
	}
	t = storageCardPayload(t)
	v := decisionView{ID: t.ID, Kind: decisionKindStorage, Status: status, Question: "storage_cleanup", Options: []string{"confirm", "reject"}, CreatedAt: t.CreatedAt, ExpiresAt: &t.ExpiresAt, Storage: &t, Asker: decisionAsker{Kind: t.ActorKind}}
	if t.ActorKind == "session" {
		v.SessionID = t.ActorID
	}
	if t.ConfirmKey != "" {
		v.AnsweredBy = decisionByUser
		v.Answer = "confirm"
	}
	if t.State == "rejected" {
		v.Answer = "reject"
		v.AnsweredBy = decisionByUser
	}
	return v
}

// storageCardPayload trims a copy for a card, a frame or an agent's context:
// at most storageCardMax items, those with references first, and as many
// results, unfinished ones first. Selections go only past that size. Totals
// stay in Group and Job; the full ticket is kite_get_storage_cleanup's.
func storageCardPayload(t storageCleanup) storageCleanup {
	if t.Group == nil {
		t.Group = &ext.StorageCleanupGroup{ID: t.ID, Tickets: 1, Items: len(t.Items), Bytes: t.Bytes}
	}
	if len(t.Items) > storageCardMax {
		t.Items = storageCardFirst(t.Items, func(i storageFileItem) bool { return len(i.Refs) > 0 })
	}
	if len(t.Results) > storageCardMax {
		t.Results = storageCardFirst(t.Results, func(r storageCleanupResult) bool { return r.State != "purged" && r.State != "trashed" })
	}
	if len(t.Selections) > storageCardMax {
		t.Selections = []storageSelection{}
	}
	return t
}

// storageCardFirst keeps storageCardMax entries in their order, preferring keep.
func storageCardFirst[T any](all []T, keep func(T) bool) []T {
	out := make([]T, 0, storageCardMax)
	for _, pass := range []bool{true, false} {
		for _, v := range all {
			if len(out) < storageCardMax && keep(v) == pass {
				out = append(out, v)
			}
		}
	}
	return out
}
func storageDecisionRecord(t storageCleanup) AgentDecision {
	v := storageDecisionView(t)
	d := AgentDecision{ID: t.ID, Owner: t.Owner, Question: "storage_cleanup", Status: v.Status, Answer: v.Answer, ResolvedBy: v.AnsweredBy, CreatedAt: t.CreatedAt, ExpiresAt: &t.ExpiresAt}
	if t.ActorKind == "session" {
		d.SessionID = t.ActorID
	} else if t.ActorKind == "credential" {
		d.AskerCredential = t.ActorID
	}
	return d
}
func (a *App) broadcastStorageDecision(t storageCleanup) {
	// A web preview has no card; of a machine removal's group, only the first ticket is the card.
	if t.DecisionID == "" || t.ActorKind == "user" && t.DecisionID != t.ID {
		return
	}
	v := storageDecisionView(t)
	kind := sessiontools.EventDecisionRequested
	if v.Status == decisionExpired {
		kind = sessiontools.EventDecisionExpired
	} else if v.Status == decisionAnswered {
		kind = sessiontools.EventDecisionAnswered
	}
	record := storageDecisionRecord(t)
	a.emitDecisionEvent(t.Owner, record, kind)
	a.emitDecisionNotice(record)
	f, err := wire.NewFrame(wire.TypeDecisionUpdated, v)
	if err != nil {
		return
	}
	if a.hub != nil {
		a.hub.BroadcastFilteredConn(f, func(c *wsConn) bool { return c.decisionKinds && c.actor == t.Owner })
		a.announceAppEvent(t.Owner, "decision", v.ID)
	}
}
func (a *App) listStorageDecisions(ctx context.Context, owner string, pending bool, limit int) ([]decisionView, error) {
	out := []decisionView{}
	if a.storage == nil {
		return out, nil
	}
	if limit <= 0 || limit > 100 {
		limit = 100
	}
	query := "SELECT id FROM storage_cleanup_tickets WHERE owner=? AND decision_id<>'' AND (actor_kind<>'user' OR decision_id=id)"
	if pending {
		query += " AND (state='awaiting_user' OR (actor_kind='user' AND state='previewed')) AND expires_at>UTC_TIMESTAMP(6)"
	}
	query += " ORDER BY created_at DESC,id DESC LIMIT ?"
	rows, err := a.storage.db.QueryContext(ctx, query, owner, limit)
	if err != nil {
		return nil, err
	}
	ids := []string{}
	for rows.Next() {
		var id string
		if err = rows.Scan(&id); err != nil {
			_ = rows.Close()
			return nil, err
		}
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	for _, id := range ids {
		t, e := a.storage.getStorageCleanup(ctx, owner, id)
		if e != nil {
			return nil, e
		}
		out = append(out, storageDecisionView(t))
	}
	return out, nil
}
func (a *App) answerStorageDecision(c *gin.Context) {
	owner, err := a.resolveWebActor(c)
	if err != nil {
		c.JSON(401, gin.H{"error": "unauthorized"})
		return
	}
	if !a.decisionUser(c, scopeApprovalsWrite) {
		storageWriteError(c, storageErr("storage_confirm_requires_user"))
		return
	}
	if err = a.storageReady(); err != nil {
		storageWriteError(c, err)
		return
	}
	id := c.Param("id")
	app := !a.isUserWebSession(c)
	var raw []byte
	if app {
		var ok bool
		if raw, ok = readCardBody(c, 4096); !ok {
			return
		}
	}
	var in struct {
		PreviewHash           string `json:"previewHash"`
		Answer                string `json:"answer"`
		Key                   string `json:"key"`
		Mode                  string `json:"mode"`
		AckRefs               bool   `json:"ackRefs"`
		IdempotencyKey        string `json:"idempotencyKey"`
		AcknowledgeReferences bool   `json:"acknowledgeReferences"`
	}
	if decodeStrictJSONBody(c, 4096, &in) != nil {
		storageWriteError(c, storageErr("storage_invalid_request"))
		return
	}
	if in.Key != "" {
		if in.IdempotencyKey != "" && in.IdempotencyKey != in.Key {
			storageWriteError(c, storageErr("storage_invalid_request"))
			return
		}
		in.IdempotencyKey = in.Key
	}
	in.AcknowledgeReferences = in.AcknowledgeReferences || in.AckRefs
	t, err := a.storage.getStorageCleanup(c.Request.Context(), owner, id)
	if err != nil {
		storageWriteError(c, err)
		return
	}
	if in.Mode != "" && in.Mode != t.Mode {
		storageWriteError(c, storageErr("storage_preview_stale"))
		return
	}
	// A machine removal's group is answered as one: any member's id names it.
	group := ""
	if t.ActorKind == "user" && t.DecisionID != "" {
		group = t.DecisionID
	}
	confirmApp := app && !isArchiveDeleteTicket(t)
	if confirmApp && a.denyDemoCard(c, owner, id) {
		return
	}
	if in.Answer == "reject" {
		if group != "" {
			err = a.storage.rejectStorageGroup(c.Request.Context(), owner, group, true)
		} else {
			err = a.storage.rejectStorage(c.Request.Context(), owner, id, true)
		}
		if err != nil {
			storageWriteError(c, err)
			return
		}
		t, _ = a.storage.getStorageCleanup(c.Request.Context(), owner, id)
		a.broadcastStorageDecision(t)
		c.JSON(200, gin.H{"decision": storageDecisionView(t), "cleanup": t})
		return
	}
	if in.Answer != "" && in.Answer != "confirm" {
		storageWriteError(c, storageErr("storage_invalid_request"))
		return
	}
	var approval *appApproval
	if confirmApp && group != "" {
		// 整组清除只在网页办：摘要只绑首张单。验票之前拒，票不核销。
		a.auditConfirm(c, owner, ext.ConfirmOp{Action: ext.ConfirmCardAnswer, Resource: id}, "", "denied", codeUnavailable)
		cardError(c, http.StatusServiceUnavailable, codeUnavailable)
		return
	}
	if confirmApp {
		var ok bool
		if approval, ok = a.appCardApproval(c, owner, id, raw); !ok {
			return
		}
	} else if t.Mode == "purge" && !a.requireOpPassword(c, owner) {
		return
	}
	external, unknown := a.storage.references(c.Request.Context(), owner, t.Selections)
	if approval != nil {
		// 应用先比看到的那一份，内容变了回现状；网页只认此刻查得到查不到。
		unknown = storageAppRefsUnknown(t, unknown)
		if in.PreviewHash != storageAppDigest(t.Hash, unknown) {
			a.replyPreview(c, approval, in.PreviewHash, storageDecisionView(t))
			return
		}
	}
	if unknown && t.Mode == "purge" && !in.AcknowledgeReferences {
		storageWriteError(c, storageErr("storage_references_ack_required"))
		return
	}
	if approval != nil {
		if !ids.ValidIdemKey(in.IdempotencyKey) {
			storageWriteError(c, storageErr("storage_invalid_request"))
			return
		}
		if !a.consumeConfirm(c, approval.proof) {
			return
		}
	}
	var result storageCleanup
	if group != "" {
		result, err = a.storage.confirmStorageGroup(c.Request.Context(), owner, group, in.IdempotencyKey, true, in.AcknowledgeReferences, external)
	} else {
		result, err = a.storage.confirmStorage(c.Request.Context(), owner, id, in.IdempotencyKey, true, in.AcknowledgeReferences, external)
	}
	if approval != nil {
		outcome := ""
		if err != nil {
			outcome = storageFileCode(err)
		}
		a.auditAppResult(c, approval, outcome)
	}
	if err != nil {
		storageWriteError(c, err)
		return
	}
	a.broadcastStorageDecision(result)

	if jobOnly, _ := c.Get("storageCleanupJobResponse"); jobOnly == true {
		c.JSON(200, result.Job)
		return
	}
	c.JSON(200, gin.H{"decision": storageDecisionView(result), "cleanup": result, "job": result.Job})
}

// getStorageDecision reads a cleanup card by id, for its owner only: another
// account, or an id that is not a ticket, gets the same 404.
func (a *App) getStorageDecision(c *gin.Context, actor, id string) {
	if !a.decisionUser(c, scopeApprovalsRead) || actor == "" || a.storage == nil {
		c.JSON(404, gin.H{"error": "not_found"})
		return
	}
	t, err := a.storage.getStorageCleanup(c.Request.Context(), actor, id)
	if storageFileCode(err) == "storage_item_not_found" {
		c.JSON(404, gin.H{"error": "not_found"})
		return
	}
	if err != nil {
		storageWriteError(c, err)
		return
	}
	c.Header("Cache-Control", "no-store")
	c.JSON(200, gin.H{"decision": storageDecisionView(t)})
}
func storageDecisionToolValue(t storageCleanup) map[string]any {
	b, _ := json.Marshal(storageDecisionView(t))
	var out map[string]any
	_ = json.Unmarshal(b, &out)
	return out
}
